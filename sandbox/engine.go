package sandbox

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

//go:embed qjs.wasm
var qjsWasm []byte

// Коды возврата sb_run (enum ST_* в csrc/sandbox.c).
const (
	stOK          = 0
	stSyntax      = 1
	stScript      = 2
	stInterrupted = 3
	stMemory      = 4
	stStack       = 5
	stAborted     = 6
	stInternal    = 7
)

// Флаги sb_flags (csrc/sandbox.c).
const (
	flagOOM      = 1
	flagAborted  = 2
	flagTimedOut = 4
)

// Options — настройки движка.
type Options struct {
	// PoolSize — сколько простаивающих экземпляров держать для повторного
	// использования. 0 (по умолчанию) и отрицательное значение — режим
	// «экземпляр на запуск»: каждый запуск идёт на свежем экземпляре, который
	// закрывается после него, и порча кучи одного запуска не переходит в
	// следующий (цена — создание экземпляра, p95 ~0,2 мс). Положительное
	// значение включает пул; одновременных запусков может быть больше
	// PoolSize: лишние экземпляры создаются и закрываются по ходу.
	PoolSize int
	// MaxMemoryBytes — предел линейной памяти одного экземпляра wasm
	// (куча QuickJS, теневой стек 2 МиБ, служебные данные). По умолчанию 128 МиБ.
	// Limits.Memory запроса не может быть больше MaxMemoryBytes - 16 МиБ.
	// Больше MaxEngineMemory нельзя: см. её описание.
	MaxMemoryBytes uint64

	// CloseOnContextDone включает WithCloseOnContextDone у wazero: отмена
	// контекста Run обрывает гостя сразу, даже внутри долгого вызова на C
	// или зациклившегося освобождения рантайма, и Run гарантированно
	// возвращается. Цена — проверка в каждом цикле скомпилированного кода:
	// плотный цикл JS в ~6,5 раза медленнее (Loop5M 2,06 с против 0,32 с).
	// Без него Run возвращается, только когда гость сам дошёл до опроса срока
	// (docs/sandbox-spec.md, «Возврат Run»).
	CloseOnContextDone bool

	// BytecodeCacheBytes включает кэш скомпилированных скриптов и ограничивает
	// его память. Повторный запуск того же текста загружает байткод вместо
	// компиляции; экземпляр, рантайм и контекст остаются новыми, исходы и
	// Usage — прежними. Первый запуск текста дороже: он компилируется на
	// отдельном чистом экземпляре (docs/bytecode-cache.md). 0 (по умолчанию)
	// и отрицательное значение — без кэша.
	//
	// Под байткод экземпляр получает до 8 МиБ линейной памяти сверх
	// MaxMemoryBytes, но вместе не больше MaxEngineMemory: если
	// MaxMemoryBytes равен ей, кэша нет.
	BytecodeCacheBytes int
}

const (
	wasmPageSize       = 64 << 10
	reservedWasmMemory = 16 << 20
)

// MaxEngineMemory — верхняя граница Options.MaxMemoryBytes. Размеры в
// QuickJS считаются в 32-битном size_t; проверка умножений размеров
// (docs/sandbox-spec.md, «Переполнение размеров на wasm32») пройдена
// только для кучи меньше 512 МиБ, где массив или строка длиной 2^29
// не помещаются.
const MaxEngineMemory = 512 << 20

// Engine держит скомпилированный модуль и пул экземпляров. Безопасен для
// одновременного использования.
type Engine struct {
	rt        wazero.Runtime
	module    wazero.CompiledModule
	pool      chan *instance
	cache     *bytecodeCache // nil — выключен
	minMemory uint64         // MinMemory; тесты снимают её, чтобы проверить C ниже границы
	maxMemory uint64

	created        atomic.Int64
	lastLeaked     atomic.Uint64
	lastStartPages atomic.Uint32
	lastAllocPolls atomic.Uint32
	lastPolls      atomic.Uint64
	lastFromCode   atomic.Bool
	lastRegExps    atomic.Uint32
}

// NewEngine компилирует qjs.wasm. Компиляция — самая дорогая часть
// (сотни миллисекунд), поэтому движок создают один раз на процесс.
func NewEngine(ctx context.Context, opts Options) (*Engine, error) {
	if opts.PoolSize < 0 {
		// Небуферизованный канал: release не найдёт получателя и закроет экземпляр.
		opts.PoolSize = 0
	}
	if opts.MaxMemoryBytes == 0 {
		opts.MaxMemoryBytes = 128 << 20
	}
	if opts.MaxMemoryBytes <= reservedWasmMemory || opts.MaxMemoryBytes > MaxEngineMemory {
		return nil, fmt.Errorf("sandbox: MaxMemoryBytes must be in (%d, %d]", reservedWasmMemory, MaxEngineMemory)
	}
	memory := opts.MaxMemoryBytes
	var cache *bytecodeCache
	if room := min(maxBytecodeBytes, MaxEngineMemory-memory); opts.BytecodeCacheBytes > 0 && room > 0 {
		cache = newBytecodeCache(opts.BytecodeCacheBytes, int(room))
		memory += room
	}
	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(uint32(memory / wasmPageSize)).
		WithCloseOnContextDone(opts.CloseOnContextDone)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	if err := instantiateHostModules(ctx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, err
	}
	cm, err := rt.CompileModule(ctx, qjsWasm)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("sandbox: compile qjs.wasm: %w", err)
	}
	return &Engine{
		cache:     cache,
		rt:        rt,
		module:    cm,
		pool:      make(chan *instance, opts.PoolSize),
		minMemory: MinMemory,
		maxMemory: opts.MaxMemoryBytes - reservedWasmMemory,
	}, nil
}

// Close освобождает модуль и все экземпляры.
func (e *Engine) Close(ctx context.Context) error {
	return e.rt.Close(ctx)
}

var (
	defaultOnce   sync.Once
	defaultEngine *Engine
	defaultErr    error
)

// Run исполняет скрипт на движке по умолчанию (создаётся при первом вызове).
func Run(ctx context.Context, req Request) (Result, error) {
	defaultOnce.Do(func() {
		defaultEngine, defaultErr = NewEngine(context.Background(), Options{})
	})
	if defaultErr != nil {
		return Result{}, defaultErr
	}
	return defaultEngine.Run(ctx, req)
}

// Run исполняет скрипт. Ошибка скрипта или превышение предела возвращается
// как *Error (и лежит в Result.Error); прочие ошибки — неверный запрос или
// сбой самого движка.
func (e *Engine) Run(ctx context.Context, req Request) (Result, error) {
	p, err := e.prepare(req)
	if err != nil {
		var se *Error
		if errors.As(err, &se) {
			return Result{Error: se}, se
		}
		return Result{}, err
	}
	if ctx.Err() != nil {
		return cancelled(ctx)
	}
	code, compiled, err := e.bytecode(ctx, p, req.interruptAt)
	if err != nil {
		return Result{}, err
	}
	var prof *profiler
	var inst *instance
	if req.Profile {
		inst, prof, err = e.acquireProfiled(ctx, req.AsFunction)
	} else {
		inst, err = e.acquire(ctx)
	}
	if err != nil {
		if ctx.Err() != nil {
			// С CloseOnContextDone отмена во время создания экземпляра
			// обрывает _initialize: это исход срока, а не сбой движка.
			return cancelled(ctx)
		}
		return Result{}, err
	}
	e.lastStartPages.Store(inst.mod.Memory().Size() / wasmPageSize)

	st := &runState{ctx: ctx, req: &req, limits: p.limits, start: time.Now(), prof: prof, compiled: compiled}
	inst.state = st
	if len(code.code) == 0 {
		st.chargeCompilation() // срок вышел на ней: загружать нечего
	}
	prof.start()
	status, err := inst.run(context.WithValue(ctx, stateKey{}, st), p, code, req.Seed)
	prof.stop()
	st.usage.Duration = time.Since(st.start)
	st.usage.JSDuration = st.usage.Duration - st.usage.BridgeDuration
	inst.state = nil
	e.lastPolls.Store(st.polls)
	if err != nil {
		// Ловушка wasm или сбой обвязки: состояние экземпляра неизвестно.
		inst.close()
		if te := st.trapError(inst.flags, err); te != nil {
			// Ловушка при поднятом флаге предела — его исход: например,
			// недосмотренный отказ выделения в C.
			return Result{Error: te, Logs: st.logs, LogsTruncated: st.logsTruncated, Usage: st.usage, Profile: st.profile()}, te
		}
		return Result{}, fmt.Errorf("sandbox: run: %w", err)
	}
	e.lastLeaked.Store(inst.leaked)
	e.lastAllocPolls.Store(inst.allocPolls)
	e.lastFromCode.Store(inst.fromCode)
	e.lastRegExps.Store(inst.regexps)
	if inst.leaked != 0 || inst.flags != 0 || prof != nil {
		// Рантайм освободился не целиком, или запуск упёрся в предел,
		// срок или обрыв: пути отказа в C проверены хуже обычных, поэтому
		// экземпляр больше не используем. Профильный — всегда на один запуск.
		inst.close()
	} else {
		e.release(inst)
	}
	return st.result(status)
}

// cancelled — исход запуска, контекст которого отменён до исполнения скрипта.
func cancelled(ctx context.Context) (Result, error) {
	cause := context.Cause(ctx)
	e := &Error{Kind: KindTimeout, Message: cause.Error(), cause: cause}
	return Result{Error: e}, e
}

// prepared — проверенный и закодированный для sb_run запрос.
type prepared struct {
	limits Limits
	source []byte
	input  []byte
	tools  []byte
}

// Часы скрипта идут через WASI clock_time_get — беззнаковые наносекунды от
// начала эпохи, поэтому Now вне [1970, 2262) не представим.
var (
	minNow = time.Unix(0, 0)
	maxNow = time.Unix(0, math.MaxInt64)
)

func (e *Engine) prepare(req Request) (prepared, error) {
	p := prepared{limits: req.Limits.withDefaults(), source: []byte(req.Source), input: []byte(req.Input)}
	if err := p.limits.validate(e.minMemory, e.maxMemory); err != nil {
		return p, err
	}
	if !req.Now.IsZero() && (req.Now.Before(minNow) || req.Now.After(maxNow)) {
		return p, fmt.Errorf("sandbox: Now %v is outside [%v, %v]", req.Now, minNow.UTC(), maxNow.UTC())
	}
	if len(p.input) == 0 {
		p.input = []byte("null")
	} else if !json.Valid(p.input) {
		return p, errors.New("sandbox: Input is not valid JSON")
	}
	if len(req.Source) > p.limits.MaxSourceBytes {
		// Разбор и компиляция идут без срока дольше всего остального;
		// предел на длину текста ограничивает их заранее.
		return p, &Error{Kind: KindSourceLimit, Message: fmt.Sprintf("source exceeds %d bytes", p.limits.MaxSourceBytes)}
	}
	if req.AsFunction {
		// Обёртка на той же первой строке: номера строк в стеке и в
		// синтаксических ошибках не сдвигаются (сдвигается только колонка
		// первой строки).
		p.source = []byte(asFunctionPrefix + req.Source + "\n})()")
	}
	var err error
	p.tools, err = encodeTools(req.Tools)
	return p, err
}

// asFunctionPrefix — обёртка Request.AsFunction перед текстом скрипта.
const asFunctionPrefix = "(async function () {"

func encodeTools(names []string) ([]byte, error) {
	var b strings.Builder
	for _, n := range names {
		// Неверный UTF-8 JS заменил бы на U+FFFD, и разные имена совпали бы.
		if n == "" || strings.IndexByte(n, 0) >= 0 || !utf8.ValidString(n) {
			return nil, fmt.Errorf("sandbox: invalid tool name %q", n)
		}
		b.WriteString(n)
		b.WriteByte(0)
	}
	return []byte(b.String()), nil
}

func (e *Engine) acquire(ctx context.Context) (*instance, error) {
	select {
	case inst := <-e.pool:
		return inst, nil
	default:
	}
	return e.newInstance(ctx)
}

func (e *Engine) newInstance(ctx context.Context) (*instance, error) {
	inst, err := newInstance(ctx, e.rt, e.module)
	if err != nil {
		return nil, err
	}
	e.created.Add(1)
	return inst, nil
}

func (e *Engine) release(inst *instance) {
	select {
	case e.pool <- inst:
	default:
		inst.close()
	}
}

// instance — экземпляр модуля wasm. Используется одним запуском за раз.
type instance struct {
	mod      api.Module
	alloc    api.Function
	free     api.Function
	runFn    api.Function
	peak     api.Function
	leak     api.Function
	polls    api.Function
	flagsFn  api.Function
	codeFn   api.Function
	regexpFn api.Function
	state    *runState

	leaked     uint64
	allocPolls uint32
	flags      uint32 // sb_flags последнего запуска
	fromCode   bool   // последний запуск загрузил скрипт из байткода
	regexps    uint32 // сколько шаблонов регулярок он скомпилировал
}

func newInstance(ctx context.Context, rt wazero.Runtime, cm wazero.CompiledModule) (*instance, error) {
	inst := &instance{}
	// Без ФС, переменных окружения, аргументов и stdio. Часы WASI
	// обслуживает наш модуль wasi_snapshot_preview1 (wasi.go).
	cfg := wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize")
	mod, err := rt.InstantiateModule(ctx, cm, cfg)
	if err != nil {
		return nil, fmt.Errorf("sandbox: instantiate: %w", err)
	}
	inst.mod = mod
	inst.alloc = mod.ExportedFunction("sb_alloc")
	inst.free = mod.ExportedFunction("sb_free")
	inst.runFn = mod.ExportedFunction("sb_run")
	inst.peak = mod.ExportedFunction("sb_peak")
	inst.leak = mod.ExportedFunction("sb_leaked")
	inst.polls = mod.ExportedFunction("sb_alloc_polls")
	inst.flagsFn = mod.ExportedFunction("sb_flags")
	inst.codeFn = mod.ExportedFunction("sb_from_bytecode")
	inst.regexpFn = mod.ExportedFunction("sb_regexp_compiles")
	return inst, nil
}

func (i *instance) close() {
	_ = i.mod.Close(context.Background())
}

// put копирует b в память модуля и дописывает нулевой байт.
func (i *instance) put(ctx context.Context, b []byte) (uint32, error) {
	res, err := i.alloc.Call(ctx, uint64(len(b)+1))
	if err != nil {
		return 0, err
	}
	ptr := uint32(res[0])
	if ptr == 0 {
		return 0, errors.New("sb_alloc returned NULL")
	}
	mem := i.mod.Memory()
	if !mem.Write(ptr, b) || !mem.WriteByte(ptr+uint32(len(b)), 0) {
		return 0, errors.New("write out of range")
	}
	return ptr, nil
}

func (i *instance) run(ctx context.Context, p prepared, code bytecode, seed uint64) (int32, error) {
	// Буферы запроса копируются до запуска. Контекст копирования не
	// отменяется вместе с запуском, чтобы отмена не оборвала служебные вызовы.
	bg := context.WithoutCancel(ctx)
	var ptrs [4]uint32
	for n, b := range [][]byte{p.source, p.input, p.tools, code.code} {
		ptr, err := i.put(bg, b)
		if err != nil {
			return 0, err
		}
		ptrs[n] = ptr
	}
	res, err := i.runFn.Call(ctx,
		uint64(ptrs[0]), uint64(len(p.source)),
		uint64(ptrs[1]), uint64(len(p.input)),
		uint64(ptrs[2]), uint64(len(p.tools)),
		uint64(ptrs[3]), uint64(len(code.code)), uint64(code.grow),
		p.limits.Memory, uint64(p.limits.StackBytes), seed)
	i.flags = 0
	if r, ferr := i.flagsFn.Call(bg); ferr == nil {
		i.flags = uint32(r[0])
	}
	if err != nil {
		// После ловушки куча гостя может быть испорчена, и sb_free на ней
		// способен зациклиться: буферы не освобождаем, экземпляр закроет Run.
		return 0, err
	}
	for _, ptr := range ptrs {
		_, _ = i.free.Call(bg, uint64(ptr))
	}
	if r, err := i.peak.Call(bg); err == nil {
		i.state.usage.PeakMemoryBytes = r[0]
	}
	if r, err := i.leak.Call(bg); err == nil {
		i.leaked = r[0]
	}
	if r, err := i.polls.Call(bg); err == nil {
		i.allocPolls = uint32(r[0])
	}
	if r, err := i.codeFn.Call(bg); err == nil {
		i.fromCode = r[0] != 0
	}
	if r, err := i.regexpFn.Call(bg); err == nil {
		i.regexps = uint32(r[0])
	}
	return int32(res[0]), nil
}
