package sandbox

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// bytecode — скомпилированный скрипт. Пустой code — байткода нет: скрипт
// компилируется из текста в самом запуске.
type bytecode struct {
	code []byte
	grow uint32 // прирост памяти рантайма при компиляции
}

// maxBytecodeBytes — наибольший байткод, который получает запуск. Он лежит в
// линейной памяти вне Limits.Memory, и экземпляр получает под него столько же
// сверх MaxMemoryBytes: байткод не отнимает память, которой запуску без кэша
// хватило бы.
const maxBytecodeBytes = 8 << 20

// compilation — расход компиляции для кэша: время и опросы срока.
type compilation struct {
	time  time.Duration
	polls uint64
}

// cacheKey — всё, от чего зависит результат компиляции. Пределы в ключе ради
// запомненных отказов: больший предел мог бы дать байткод.
type cacheKey struct {
	source [sha256.Size]byte
	stack  uint32
	memory uint64
}

func newCacheKey(p prepared) cacheKey {
	return cacheKey{source: sha256.Sum256(p.source), stack: p.limits.StackBytes, memory: p.limits.Memory}
}

// cacheEntryOverhead — оценка служебной памяти записи: без неё пустые записи
// не расходовали бы предел.
const cacheEntryOverhead = 256

// bytecodeCache — LRU с пределом по памяти. Байты после put не меняются, и
// гость получает их копию.
type bytecodeCache struct {
	max      int
	maxCode  int          // байткод длиннее не хранится
	compiled atomic.Int64 // сколько раз скрипт компилировался для кэша

	mu    sync.Mutex
	used  int
	order *list.List // *cacheEntry, свежие впереди
	items map[cacheKey]*list.Element
}

type cacheEntry struct {
	key cacheKey
	bc  bytecode
}

func (e *cacheEntry) size() int { return len(e.bc.code) + cacheEntryOverhead }

// newBytecodeCache: room — место под байткод в экземпляре запуска.
func newBytecodeCache(maxBytes, room int) *bytecodeCache {
	return &bytecodeCache{max: maxBytes, maxCode: min(room, maxBytes-cacheEntryOverhead), order: list.New(), items: make(map[cacheKey]*list.Element)}
}

func (c *bytecodeCache) get(k cacheKey) (bytecode, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[k]
	if !ok {
		return bytecode{}, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*cacheEntry).bc, true
}

// put запоминает байткод не длиннее maxCode.
func (c *bytecodeCache) put(k cacheKey, bc bytecode) {
	entry := &cacheEntry{key: k, bc: bc}
	if entry.size() > c.max {
		return // предел меньше и пустой записи
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[k]; ok {
		return // одновременный промах: байты те же
	}
	c.items[k] = c.order.PushFront(entry)
	c.used += entry.size()
	for c.used > c.max {
		last := c.order.Back()
		old := c.order.Remove(last).(*cacheEntry)
		delete(c.items, old.key)
		c.used -= old.size()
	}
}

// bytecode отдаёт байткод для запуска p из кэша или снимает его на чистом
// экземпляре; пустой — запуск идёт по тексту. compiled — расход компиляции,
// если она была: его несёт запуск, который загрузил этот байткод или не начался
// из-за исчерпанного срока. Ошибка — сбой движка; неудача компиляции ошибкой не
// считается, о ней сообщит запуск.
func (e *Engine) bytecode(ctx context.Context, p prepared, interruptAt uint64) (bc bytecode, compiled compilation, err error) {
	if e.cache == nil {
		return bytecode{}, compilation{}, nil
	}
	key := newCacheKey(p)
	if bc, ok := e.cache.get(key); ok {
		return bc, compilation{}, nil
	}
	e.cache.compiled.Add(1)
	// Только новый экземпляр: в экземпляре из пула исполнялся чужой код, и
	// испорченная им память могла бы изменить байткод для всех.
	inst, err := e.newInstance(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return bytecode{}, compilation{}, nil // исход отмены сообщит запуск
		}
		return bytecode{}, compilation{}, err
	}
	defer inst.close()

	st := &runState{ctx: ctx, req: &Request{interruptAt: interruptAt}, limits: p.limits, start: time.Now()}
	gctx := context.WithValue(ctx, stateKey{}, st)
	ok, err := inst.compile(gctx, p)
	compiled = compilation{time: time.Since(st.start), polls: st.polls}
	if ctx.Err() != nil || inst.flags&flagTimedOut != 0 {
		// Срок — исход этого запуска, а не свойство текста: запуск
		// начнётся с исчерпанным бюджетом и сам его сообщит.
		return bytecode{}, compiled, nil
	}
	if err == nil && ok {
		bc, err = inst.serialize(gctx)
		if ctx.Err() != nil {
			return bytecode{}, compiled, nil
		}
	}
	if err != nil || len(bc.code) == 0 || len(bc.code) > e.cache.maxCode {
		// Пустая запись: этот текст запуски компилируют сами, поэтому
		// расход этой попытки на них не ложится. Ловушка — такой же отказ:
		// о ней тоже сообщит запуск.
		e.cache.put(key, bytecode{})
		return bytecode{}, compilation{}, nil
	}
	e.cache.put(key, bc)
	return bc, compiled, nil
}

// compile компилирует p.source; false — скрипт не скомпилировался.
func (i *instance) compile(ctx context.Context, p prepared) (bool, error) {
	bg := context.WithoutCancel(ctx)
	src, err := i.put(bg, p.source)
	if err != nil {
		return false, err
	}
	res, err := i.mod.ExportedFunction("sb_compile").Call(ctx,
		uint64(src), uint64(len(p.source)), p.limits.Memory, uint64(p.limits.StackBytes))
	if r, ferr := i.flagsFn.Call(bg); ferr == nil {
		i.flags = uint32(r[0])
	}
	if err != nil {
		return false, err
	}
	return res[0] != 0, nil
}

// serialize снимает байткод последнего compile; пустой — снять не удалось.
func (i *instance) serialize(ctx context.Context) (bytecode, error) {
	n, err := i.mod.ExportedFunction("sb_serialize").Call(ctx)
	if err != nil || n[0] == 0 {
		return bytecode{}, err
	}
	ptr, err := i.mod.ExportedFunction("sb_bytecode").Call(ctx)
	if err != nil {
		return bytecode{}, err
	}
	grow, err := i.mod.ExportedFunction("sb_bytecode_grow").Call(ctx)
	if err != nil {
		return bytecode{}, err
	}
	view, ok := i.mod.Memory().Read(uint32(ptr[0]), uint32(n[0]))
	if !ok {
		return bytecode{}, errors.New("bytecode out of range")
	}
	// Копия: view — память экземпляра, который сейчас закроется.
	return bytecode{code: bytes.Clone(view), grow: uint32(grow[0])}, nil
}
