package sandbox

import "context"

// LastLeakedBytes — сколько байт рантайма QuickJS осталось занятым после
// последнего запуска.
func LastLeakedBytes(e *Engine) uint64 { return e.lastLeaked.Load() }

// InstancesCreated — сколько экземпляров wasm создал движок.
func InstancesCreated(e *Engine) int64 { return e.created.Load() }

// MemoryPages — размер линейной памяти простаивающего экземпляра в страницах.
func MemoryPages(e *Engine) uint32 {
	inst := <-e.pool
	defer func() { e.pool <- inst }()
	return inst.mod.Memory().Size() / wasmPageSize
}

// NewEngineCloseOnContextDone — движок с WithCloseOnContextDone у wazero
// (для сравнения в бенчмарке).
func NewEngineCloseOnContextDone(ctx context.Context) (*Engine, error) {
	return NewEngine(ctx, Options{CloseOnContextDone: true})
}

// WasmBytes — встроенный qjs.wasm.
var WasmBytes = qjsWasm

// NewInstanceAndClose создаёт и закрывает экземпляр модуля (для бенчмарка).
func NewInstanceAndClose(ctx context.Context, e *Engine) error {
	inst, err := newInstance(ctx, e.rt, e.module)
	if err != nil {
		return err
	}
	inst.close()
	return nil
}

// FreshInstancePages — размер линейной памяти только что созданного
// экземпляра (после _initialize) в страницах.
func FreshInstancePages(ctx context.Context, e *Engine) (uint32, error) {
	inst, err := newInstance(ctx, e.rt, e.module)
	if err != nil {
		return 0, err
	}
	defer inst.close()
	return inst.mod.Memory().Size() / wasmPageSize, nil
}

// LastStartPages — размер линейной памяти экземпляра в начале последнего запуска.
func LastStartPages(e *Engine) uint32 { return e.lastStartPages.Load() }

// LastAllocPolls — сколько раз аллокатор спрашивал хост о сроке в последнем запуске.
func LastAllocPolls(e *Engine) uint32 { return e.lastAllocPolls.Load() }

// DisableMemoryFloor снимает MinMemory: тесты проверяют C на пределах ниже неё.
func DisableMemoryFloor(e *Engine) { e.minMemory = 0 }

// WithInterruptAt — запрос, в котором срок «истекает» на n-м опросе хоста
// (n > 0): позиция прерывания задаётся точно, без часов.
func WithInterruptAt(r Request, n uint64) Request {
	r.interruptAt = n
	return r
}

// LastPolls — сколько раз гость спрашивал хост о сроке в последнем запуске.
func LastPolls(e *Engine) uint64 { return e.lastPolls.Load() }

// CacheStats — состояние кэша байткода: записи, их размер и число компиляций.
func CacheStats(e *Engine) (entries, bytes int, compiled int64) {
	e.cache.mu.Lock()
	defer e.cache.mu.Unlock()
	return e.cache.order.Len(), e.cache.used, e.cache.compiled.Load()
}

// CachedBytecode — байткод запроса в кэше; ok — запись есть (пустой байткод —
// запомненный отказ).
func CachedBytecode(e *Engine, r Request) (code []byte, ok bool) {
	p, err := e.prepare(r)
	if err != nil {
		return nil, false
	}
	bc, ok := e.cache.get(newCacheKey(p))
	return bc.code, ok
}

// LastFromBytecode — последний запуск загрузил скрипт из байткода.
func LastFromBytecode(e *Engine) bool { return e.lastFromCode.Load() }

// LastRegExpCompiles — сколько шаблонов регулярок скомпилировал последний запуск.
func LastRegExpCompiles(e *Engine) uint32 { return e.lastRegExps.Load() }

// IdleInstances — сколько экземпляров простаивает в пуле.
func IdleInstances(e *Engine) int { return len(e.pool) }

// SerializationFails — скрипт компилируется, но снять его байткод не удаётся.
func SerializationFails(e *Engine, r Request) bool {
	p, err := e.prepare(r)
	if err != nil {
		return false
	}
	ctx := context.Background()
	inst, err := e.newInstance(ctx)
	if err != nil {
		return false
	}
	defer inst.close()
	if ok, err := inst.compile(ctx, p); err != nil || !ok {
		return false
	}
	bc, err := inst.serialize(ctx)
	return err != nil || len(bc.code) == 0
}

// CheckUsableSize сверяет размер блока из заголовка с malloc_usable_size на
// выделениях: первое число пары — размер, второе — размер после realloc.
func CheckUsableSize(ctx context.Context, e *Engine, sizes [][2]uint32) (bad [][2]uint32, err error) {
	inst, err := newInstance(ctx, e.rt, e.module)
	if err != nil {
		return nil, err
	}
	defer inst.close()
	check := inst.mod.ExportedFunction("sb_check_usable_size")
	for _, s := range sizes {
		res, err := check.Call(ctx, uint64(s[0]), uint64(s[1]))
		if err != nil {
			return nil, err
		}
		if res[0] == 0 {
			bad = append(bad, s)
		}
	}
	return bad, nil
}
