package sandbox

import (
	"context"
	"fmt"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Коды ошибок WASI preview1.
const (
	wasiErrnoSuccess = 0
	wasiErrnoBadf    = 8
	wasiErrnoInval   = 28
)

// instantiateWASI регистрирует свой wasi_snapshot_preview1 вместо модуля
// wazero: ровно те функции, что импортирует qjs.wasm, и ни одной
// возможности. Файловых дескрипторов нет (EBADF на всё, включая stdout),
// часы показывают Request.Now запуска. Новый импорт WASI в qjs.wasm не
// пройдёт инстанцирование — это и нужно: его надо осознанно добавить сюда.
func instantiateWASI(ctx context.Context, rt wazero.Runtime) error {
	i32, i64 := api.ValueTypeI32, api.ValueTypeI64
	b := rt.NewHostModuleBuilder("wasi_snapshot_preview1")
	fn := func(name string, f api.GoModuleFunc, params ...api.ValueType) {
		b.NewFunctionBuilder().WithGoModuleFunction(f, params, []api.ValueType{i32}).Export(name)
	}
	fn("clock_time_get", wasiClockTimeGet, i32, i64, i32)
	fn("fd_close", wasiBadf, i32)
	fn("fd_fdstat_get", wasiBadf, i32, i32)
	fn("fd_seek", wasiBadf, i32, i64, i32, i32)
	fn("fd_write", wasiBadf, i32, i32, i32, i32)
	if _, err := b.Instantiate(ctx); err != nil {
		return fmt.Errorf("sandbox: wasi module: %w", err)
	}
	return nil
}

func wasiBadf(_ context.Context, _ api.Module, stack []uint64) {
	stack[0] = wasiErrnoBadf
}

// wasiClockTimeGet отдаёт Request.Now для любых часов: и Date.now(), и
// монотонные часы детерминированы и не раскрывают время хоста.
func wasiClockTimeGet(ctx context.Context, mod api.Module, stack []uint64) {
	id, resultPtr := uint32(stack[0]), uint32(stack[2])
	if id > 3 {
		stack[0] = wasiErrnoInval
		return
	}
	var ns uint64
	if st := stateFrom(ctx); st != nil && !st.req.Now.IsZero() {
		ns = uint64(st.req.Now.UnixNano())
	}
	if !putUint64(mod, resultPtr, ns) {
		stack[0] = wasiErrnoInval
		return
	}
	stack[0] = wasiErrnoSuccess
}
