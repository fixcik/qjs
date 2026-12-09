package sandbox

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Коды ответа моста (enum BRIDGE_* в csrc/sandbox.c).
const (
	bridgeOK        = 0
	bridgeHostError = 1
	bridgeAbort     = 2
)

// Виды выдачи host_output (enum OUT_* в csrc/sandbox.c).
const (
	outResult = 0
	outError  = 1
	outStack  = 2
	outLog    = 3
)

// maxErrorText — предел текста ошибки и стека, которые попадают в Error.
const maxErrorText = 16 << 10

type stateKey struct{}

// runState — состояние одного запуска; host-функции находят его в контексте
// вызова wazero.
type runState struct {
	ctx    context.Context // контекст вызывающего: его отмена прерывает и JS, и Host.Call
	req    *Request
	limits Limits
	start  time.Time

	pending []byte // ответ моста, который заберёт host_take

	value         []byte
	valueTooLarge bool
	errText       string
	stack         string
	logs          []string
	logBytes      int
	logsTruncated bool

	abort *Error // превышение предела моста
	usage Usage
}

func stateFrom(ctx context.Context) *runState {
	st, _ := ctx.Value(stateKey{}).(*runState)
	return st
}

func instantiateHostModules(ctx context.Context, rt wazero.Runtime) error {
	b := rt.NewHostModuleBuilder("sandbox")
	i32 := api.ValueTypeI32
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostInterrupt), nil, []api.ValueType{i32}).Export("interrupt")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostCall), []api.ValueType{i32, i32, i32, i32, i32}, []api.ValueType{i32}).Export("call")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostTake), []api.ValueType{i32}, nil).Export("take")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostOutput), []api.ValueType{i32, i32, i32}, nil).Export("output")
	if _, err := b.Instantiate(ctx); err != nil {
		return fmt.Errorf("sandbox: host module: %w", err)
	}
	return instantiateWASI(ctx, rt)
}

// hostInterrupt вызывается обработчиком прерываний QuickJS: примерно раз
// в 10 000 шагов интерпретатора, после каждого вызова встроенной функции на C
// и раз в 256 выделений памяти.
func hostInterrupt(ctx context.Context, _ api.Module, stack []uint64) {
	st := stateFrom(ctx)
	if st != nil && st.expired() {
		stack[0] = 1
		return
	}
	stack[0] = 0
}

// expired: отменён контекст вызывающего или исчерпан Limits.Timeout.
// Срок — время исполнения JS: время внутри Host.Call не считается, у тулов
// свои сроки, а общий аварийный предел хост задаёт отменой контекста.
func (st *runState) expired() bool {
	if st.ctx.Err() != nil {
		return true
	}
	return st.jsTime() > st.limits.Timeout
}

// jsTime — часы бюджета: время запуска без времени внутри Host.Call.
func (st *runState) jsTime() time.Duration {
	return time.Since(st.start) - st.usage.BridgeDuration
}

func read(mod api.Module, ptr, n uint32) []byte {
	b, ok := mod.Memory().Read(ptr, n)
	if !ok {
		panic(fmt.Errorf("sandbox: guest memory read out of range"))
	}
	return b
}

func hostCall(ctx context.Context, mod api.Module, stack []uint64) {
	st := stateFrom(ctx)
	name := string(read(mod, uint32(stack[0]), uint32(stack[1])))
	args := read(mod, uint32(stack[2]), uint32(stack[3]))
	outLen := uint32(stack[4])

	code, payload := st.call(name, args)
	st.pending = payload
	if !mod.Memory().WriteUint32Le(outLen, uint32(len(payload))) {
		panic(fmt.Errorf("sandbox: guest memory write out of range"))
	}
	stack[0] = uint64(code)
}

func (st *runState) call(name string, args []byte) (int32, []byte) {
	l := st.limits
	if st.usage.BridgeCalls >= l.MaxBridgeCalls {
		return st.abortWith(fmt.Sprintf("bridge call limit %d exceeded", l.MaxBridgeCalls))
	}
	if len(args) > l.MaxBridgeArgBytes {
		return st.abortWith(fmt.Sprintf("tools.%s: arguments are %d bytes, limit %d", name, len(args), l.MaxBridgeArgBytes))
	}
	st.usage.BridgeCalls++
	if st.req.Host == nil {
		return bridgeHostError, []byte("no host is configured for tools")
	}
	// Аргументы копируются: память модуля может измениться после возврата.
	callStart := time.Now()
	res, err := st.req.Host.Call(st.ctx, name, json.RawMessage(append([]byte(nil), args...)))
	st.usage.BridgeDuration += time.Since(callStart)
	if err != nil {
		var ab *abortError
		if errors.As(err, &ab) {
			st.abort = &Error{Kind: KindHostAbort, Message: ab.err.Error(), cause: ab.err}
			return bridgeAbort, []byte(st.abort.Message)
		}
		return bridgeHostError, []byte(err.Error())
	}
	if len(res) > l.MaxBridgeResultBytes {
		return st.abortWith(fmt.Sprintf("tools.%s: result is %d bytes, limit %d", name, len(res), l.MaxBridgeResultBytes))
	}
	if !json.Valid(res) {
		return bridgeHostError, []byte(fmt.Sprintf("tools.%s returned invalid JSON", name))
	}
	return bridgeOK, res
}

func (st *runState) abortWith(msg string) (int32, []byte) {
	st.abort = &Error{Kind: KindBridgeLimit, Message: msg}
	return bridgeAbort, []byte(msg)
}

func hostTake(ctx context.Context, mod api.Module, stack []uint64) {
	st := stateFrom(ctx)
	if !mod.Memory().Write(uint32(stack[0]), st.pending) {
		panic(fmt.Errorf("sandbox: guest memory write out of range"))
	}
	st.pending = nil
}

func hostOutput(ctx context.Context, mod api.Module, stack []uint64) {
	st := stateFrom(ctx)
	kind, ptr, n := int32(stack[0]), uint32(stack[1]), uint32(stack[2])
	switch kind {
	case outResult:
		if int(n) > st.limits.MaxResultBytes {
			st.valueTooLarge = true
			return
		}
		st.value = append([]byte(nil), read(mod, ptr, n)...)
	case outError:
		st.errText = clip(read(mod, ptr, n))
	case outStack:
		st.stack = clip(read(mod, ptr, n))
	case outLog:
		st.log(read(mod, ptr, n))
	}
}

func clip(b []byte) string {
	if len(b) > maxErrorText {
		b = b[:maxErrorText]
	}
	return string(b)
}

func (st *runState) log(line []byte) {
	room := st.limits.MaxLogBytes - st.logBytes
	if room <= 0 {
		st.logsTruncated = true
		return
	}
	if len(line) > room {
		line = line[:room]
		st.logsTruncated = true
	}
	st.logs = append(st.logs, string(line))
	st.logBytes += len(line)
}

// result собирает Result по коду sb_run.
func (st *runState) result(status int32) (Result, error) {
	res := Result{Logs: st.logs, LogsTruncated: st.logsTruncated, Usage: st.usage}
	var e *Error
	switch status {
	case stOK:
		if st.valueTooLarge {
			e = &Error{Kind: KindOutputLimit, Message: fmt.Sprintf("result exceeds %d bytes", st.limits.MaxResultBytes)}
		} else {
			res.Value = st.value
		}
	case stSyntax:
		e = &Error{Kind: KindSyntax, Message: st.errText, Stack: st.stack}
	case stScript:
		e = &Error{Kind: KindScript, Message: st.errText, Stack: st.stack}
	case stStack:
		e = &Error{Kind: KindStack, Message: st.errText, Stack: st.stack}
	case stMemory:
		e = &Error{Kind: KindMemory, Message: fmt.Sprintf("memory limit of %d bytes exceeded", st.limits.Memory)}
	case stInterrupted:
		e = st.timeoutError()
	case stAborted:
		e = st.abort
		if e == nil {
			e = &Error{Kind: KindBridgeLimit, Message: st.errText}
		}
	default:
		return res, fmt.Errorf("sandbox: internal error (status %d): %s", status, st.errText)
	}
	res.Error = e
	if e != nil {
		return res, e
	}
	return res, nil
}

func (st *runState) timeoutError() *Error {
	if err := st.ctx.Err(); err != nil {
		return &Error{Kind: KindTimeout, Message: err.Error(), cause: err}
	}
	return &Error{Kind: KindTimeout, Message: fmt.Sprintf("JS execution time limit of %v exceeded", st.limits.Timeout), cause: context.DeadlineExceeded}
}

// putUint64 пишет v в память модуля (little-endian).
func putUint64(mod api.Module, ptr uint32, v uint64) bool {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return mod.Memory().Write(ptr, b[:])
}
