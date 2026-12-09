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
	return NewEngine(ctx, Options{closeOnContextDone: true})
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
