package sandbox

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

// Options — настройки движка.
type Options struct {
	// PoolSize — сколько простаивающих экземпляров держать для повторного
	// использования. По умолчанию GOMAXPROCS. Одновременных запусков может
	// быть больше: лишние экземпляры создаются и закрываются по ходу.
	PoolSize int
	// MaxMemoryBytes — предел линейной памяти одного экземпляра wasm
	// (куча QuickJS, теневой стек 2 МиБ, служебные данные). По умолчанию 128 МиБ.
	// Limits.Memory запроса не может быть больше MaxMemoryBytes - 16 МиБ.
	MaxMemoryBytes uint64

	// closeOnContextDone включает WithCloseOnContextDone у wazero; нужен
	// только бенчмарку, который сравнивает его с обработчиком прерываний.
	closeOnContextDone bool
}

const (
	wasmPageSize       = 64 << 10
	reservedWasmMemory = 16 << 20
)

// Engine держит скомпилированный модуль и пул экземпляров. Безопасен для
// одновременного использования.
type Engine struct {
	rt        wazero.Runtime
	module    wazero.CompiledModule
	pool      chan *instance
	maxMemory uint64

	created    atomic.Int64
	lastLeaked atomic.Uint64
}

// NewEngine компилирует qjs.wasm. Компиляция — самая дорогая часть
// (сотни миллисекунд), поэтому движок создают один раз на процесс.
func NewEngine(ctx context.Context, opts Options) (*Engine, error) {
	if opts.PoolSize <= 0 {
		opts.PoolSize = runtime.GOMAXPROCS(0)
	}
	if opts.MaxMemoryBytes == 0 {
		opts.MaxMemoryBytes = 128 << 20
	}
	if opts.MaxMemoryBytes <= reservedWasmMemory {
		return nil, fmt.Errorf("sandbox: MaxMemoryBytes must exceed %d", reservedWasmMemory)
	}
	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(uint32(opts.MaxMemoryBytes / wasmPageSize)).
		WithCloseOnContextDone(opts.closeOnContextDone)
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
		rt:        rt,
		module:    cm,
		pool:      make(chan *instance, opts.PoolSize),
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
	limits := req.Limits.withDefaults()
	if err := limits.validate(e.maxMemory); err != nil {
		return Result{}, err
	}
	input := []byte(req.Input)
	if len(input) == 0 {
		input = []byte("null")
	} else if !json.Valid(input) {
		return Result{}, errors.New("sandbox: Input is not valid JSON")
	}
	tools, err := encodeTools(req.Tools)
	if err != nil {
		return Result{}, err
	}

	if err := ctx.Err(); err != nil {
		return Result{Error: &Error{Kind: KindTimeout, Message: err.Error(), cause: err}}, &Error{Kind: KindTimeout, Message: err.Error(), cause: err}
	}
	inst, err := e.acquire(ctx)
	if err != nil {
		return Result{}, err
	}

	st := &runState{ctx: ctx, req: &req, limits: limits, start: time.Now()}
	inst.state = st
	status, err := inst.run(context.WithValue(ctx, stateKey{}, st), req.Source, input, tools, limits, req.Seed)
	st.usage.Duration = time.Since(st.start)
	st.usage.JSDuration = st.usage.Duration - st.usage.BridgeDuration
	inst.state = nil
	if err != nil {
		// Ловушка wasm или сбой обвязки: состояние экземпляра неизвестно.
		inst.close()
		return Result{}, fmt.Errorf("sandbox: run: %w", err)
	}
	e.lastLeaked.Store(inst.leaked)
	if inst.leaked != 0 {
		// Рантайм освободился не целиком: экземпляр больше не используем.
		inst.close()
	} else {
		e.release(inst)
	}
	return st.result(status)
}

func encodeTools(names []string) ([]byte, error) {
	var b strings.Builder
	for _, n := range names {
		if n == "" || strings.IndexByte(n, 0) >= 0 {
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
	mod    api.Module
	alloc  api.Function
	free   api.Function
	runFn  api.Function
	peak   api.Function
	leak   api.Function
	state  *runState
	leaked uint64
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

func (i *instance) run(ctx context.Context, src string, input, tools []byte, l Limits, seed uint64) (int32, error) {
	// Буферы запроса копируются до запуска. Контекст копирования не
	// отменяется вместе с запуском, чтобы отмена не оборвала служебные вызовы.
	bg := context.WithoutCancel(ctx)
	var ptrs [3]uint32
	for n, b := range [][]byte{[]byte(src), input, tools} {
		p, err := i.put(bg, b)
		if err != nil {
			return 0, err
		}
		ptrs[n] = p
	}
	defer func() {
		for _, p := range ptrs {
			_, _ = i.free.Call(bg, uint64(p))
		}
	}()

	res, err := i.runFn.Call(ctx,
		uint64(ptrs[0]), uint64(len(src)),
		uint64(ptrs[1]), uint64(len(input)),
		uint64(ptrs[2]), uint64(len(tools)),
		l.Memory, uint64(l.StackBytes), seed)
	if err != nil {
		return 0, err
	}
	if r, err := i.peak.Call(bg); err == nil {
		i.state.usage.PeakMemoryBytes = r[0]
	}
	if r, err := i.leak.Call(bg); err == nil {
		i.leaked = r[0]
	}
	return int32(res[0]), nil
}
