package sandbox

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/sys"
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

// Пределы ToolError.Fields: ответ ошибки тула остаётся того же порядка, что
// message и code, сколько бы полей ни вернул хост.
const (
	maxToolErrorFields = 16
	maxFieldKey        = 64
	maxFieldsBytes     = 2 * maxErrorText // ключи и обрезанные значения вместе
)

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
	polls uint64    // опросы срока за запуск (для Request.interruptAt)
	prof  *profiler // nil — запуск без профиля

	compiled compilation // ещё не списанная компиляция для кэша байткода
}

func stateFrom(ctx context.Context) *runState {
	st, _ := ctx.Value(stateKey{}).(*runState)
	return st
}

func instantiateHostModules(ctx context.Context, rt wazero.Runtime) error {
	b := rt.NewHostModuleBuilder("sandbox")
	i32 := api.ValueTypeI32
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostInterrupt), nil, []api.ValueType{i32}).Export("interrupt")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostBytecodeLoaded), nil, nil).Export("bytecode_loaded")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostCall), []api.ValueType{i32, i32, i32, i32, i32}, []api.ValueType{i32}).Export("call")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostTake), []api.ValueType{i32}, nil).Export("take")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostOutput), []api.ValueType{i32, i32, i32}, nil).Export("output")
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(hostProfile), []api.ValueType{i32, i32}, nil).Export("profile")
	if _, err := b.Instantiate(ctx); err != nil {
		return fmt.Errorf("sandbox: host module: %w", err)
	}
	return instantiateWASI(ctx, rt)
}

// hostInterrupt вызывается обработчиком прерываний QuickJS: примерно раз
// в 10 000 шагов интерпретатора, перед вызовами встроенных функций на C (тем
// чаще, чем больше куча) и раз в 256 выделений памяти.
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
	st.polls++
	if st.req.interruptAt > 0 && st.polls >= st.req.interruptAt {
		return true
	}
	if st.ctx.Err() != nil {
		return true
	}
	return st.jsTime() > st.limits.Timeout
}

// hostBytecodeLoaded: скрипт загружен из байткода. Только теперь ясно, что
// запуск не станет компилировать текст сам, и компиляция для кэша — его расход.
func hostBytecodeLoaded(ctx context.Context, _ api.Module, _ []uint64) {
	if st := stateFrom(ctx); st != nil {
		st.chargeCompilation()
	}
}

// chargeCompilation списывает с запуска компиляцию для кэша, один раз.
func (st *runState) chargeCompilation() {
	c := st.compiled
	if c == (compilation{}) {
		return
	}
	st.compiled = compilation{}
	st.start = st.start.Add(-c.time)
	st.polls += c.polls
	st.prof.compiled(c.time)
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
	// Вторая линия защиты, не зависящая от проверок в C: после обрыва, по
	// истечении срока и для тула вне Request.Tools хост не вызывается.
	if st.abort != nil {
		return bridgeAbort, nil
	}
	if st.expired() {
		st.abort = st.timeoutError()
		return bridgeAbort, nil
	}
	if !slices.Contains(st.req.Tools, name) {
		return st.hostError(fmt.Errorf("sandbox: tools.%s is not in Request.Tools", name))
	}
	l := st.limits
	if st.usage.BridgeCalls >= l.MaxBridgeCalls {
		return st.abortWith(fmt.Sprintf("bridge call limit %d exceeded", l.MaxBridgeCalls))
	}
	if len(args) > l.MaxBridgeArgBytes {
		return st.abortWith(fmt.Sprintf("tools.%s: arguments are %d bytes, limit %d", name, len(args), l.MaxBridgeArgBytes))
	}
	st.usage.BridgeCalls++
	if st.req.Host == nil {
		return st.toolError(&ToolError{Code: "no_host", Message: "no host is configured for tools"})
	}
	// Аргументы копируются: память модуля может измениться после возврата.
	callStart := time.Now()
	res, err := st.callHost(name, args)
	st.usage.BridgeDuration += time.Since(callStart)
	if err != nil {
		return st.hostError(err)
	}
	if len(res) > l.MaxBridgeResultBytes {
		return st.abortWith(fmt.Sprintf("tools.%s: result is %d bytes, limit %d", name, len(res), l.MaxBridgeResultBytes))
	}
	if !json.Valid(res) {
		return st.toolError(&ToolError{Code: "invalid_result", Message: fmt.Sprintf("tools.%s returned invalid JSON", name)})
	}
	return bridgeOK, res
}

// callHost зовёт Host.Call и превращает панику хоста в *HostPanicError:
// иначе её поймал бы wazero, и Run вернул бы ошибку движка с Go-стеком в
// тексте, а исправный экземпляр был бы выброшен.
func (st *runState) callHost(name string, args []byte) (res json.RawMessage, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, &HostPanicError{Value: r, Stack: debug.Stack()}
		}
	}()
	return st.req.Host.Call(st.ctx, name, json.RawMessage(append([]byte(nil), args...)))
}

// hostError: *ToolError (без Abort) — перехватываемое исключение JS,
// всё остальное — обрыв.
func (st *runState) hostError(err error) (code int32, payload []byte) {
	// errors.As и Error() зовут методы ошибки хоста: паника в них (например,
	// у типизированного nil) — такой же обрыв, как паника Host.Call.
	defer func() {
		if r := recover(); r != nil {
			hp := &HostPanicError{Value: r, Stack: debug.Stack()}
			st.abort = &Error{Kind: KindHostAbort, Message: "host error value panicked", cause: hp}
			code, payload = bridgeAbort, nil
		}
	}()
	var ab *abortError
	var te *ToolError
	if !errors.As(err, &ab) && errors.As(err, &te) && te != nil {
		return st.toolError(te)
	}
	cause := err
	if ab != nil {
		cause = ab.err
	}
	if cause == nil {
		cause = errAbortWithoutCause
	}
	st.abort = &Error{Kind: KindHostAbort, Message: clip([]byte(cause.Error())), cause: cause}
	return bridgeAbort, nil
}

func (st *runState) toolError(te *ToolError) (int32, []byte) {
	// json.Marshal пишет ключи fields по порядку: в нём их и получит скрипт.
	payload, _ := json.Marshal(struct {
		Message string            `json:"message"`
		Code    string            `json:"code"`
		Fields  map[string]string `json:"fields,omitempty"`
	}{clip([]byte(te.Message)), clip([]byte(te.Code)), boundedFields(te.Fields)})
	return bridgeHostError, payload
}

// boundedFields отбирает поля в порядке ключей: не больше maxToolErrorFields,
// ключ не идентификатор или длиннее maxFieldKey пропускается до подсчёта,
// значение режется clip, поле сверх бюджета maxFieldsBytes пропускается, а
// следующее меньшее ещё может войти. Форму ключа гость проверяет ещё раз и
// вдобавок пропускает ключи из цепочки прототипов Error: её видит только он,
// поэтому такие ключи лимит и бюджет расходуют.
func boundedFields(in map[string]string) map[string]string {
	keys := make([]string, 0, len(in))
	for k := range in {
		if len(k) <= maxFieldKey && identifierKey(k) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var out map[string]string
	budget := maxFieldsBytes
	for _, k := range keys {
		if len(out) == maxToolErrorFields {
			break
		}
		v := clip([]byte(in[k]))
		if len(k)+len(v) > budget {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[k] = v
		budget -= len(k) + len(v)
	}
	return out
}

// identifierKey — ключ вида [A-Za-z_][A-Za-z0-9_]*, то же правило, что
// identifier_key в csrc/sandbox.c.
func identifierKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		alpha := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_'
		if !alpha && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func (st *runState) abortWith(msg string) (int32, []byte) {
	st.abort = &Error{Kind: KindBridgeLimit, Message: msg}
	return bridgeAbort, nil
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

// clip обрезает текст до maxErrorText байт, не разрывая UTF-8.
func clip(b []byte) string {
	return string(truncateUTF8(b, maxErrorText))
}

// truncateUTF8 обрезает b до n байт по границе символа UTF-8.
func truncateUTF8(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	if n <= 0 {
		return nil
	}
	b = b[:n]
	// Отступаем к началу последнего символа и отбрасываем его, если он неполон.
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				b = b[:i]
			}
			break
		}
	}
	return b
}

// log копит строки console.log в пределах MaxLogBytes. Каждая строка стоит
// len+1 байт, чтобы пустые строки тоже расходовали предел. Отрицательный
// MaxLogBytes — лог не копится.
func (st *runState) log(line []byte) {
	room := st.limits.MaxLogBytes - st.logBytes
	if room <= 0 {
		st.logsTruncated = true
		return
	}
	if len(line)+1 > room {
		line = truncateUTF8(line, room-1)
		st.logsTruncated = true
	}
	st.logs = append(st.logs, string(line))
	st.logBytes += len(line) + 1
}

// result собирает Result по коду sb_run. Порядок причин: отмена контекста
// вызывающего, обрыв от хоста, затем код sb_run.
func (st *runState) result(status int32) (Result, error) {
	res := Result{Logs: st.logs, LogsTruncated: st.logsTruncated, Usage: st.usage, Profile: st.profile()}
	var e *Error
	switch {
	case status != stOK && st.ctx.Err() != nil:
		e = st.timeoutError()
	case st.abort != nil && st.abort.Kind == KindHostAbort:
		e = st.abort
	default:
		var err error
		if e, err = st.statusError(status); err != nil {
			return res, err
		}
	}
	if e == nil {
		res.Value = st.value
		return res, nil
	}
	res.Error = e
	return res, e
}

func (st *runState) statusError(status int32) (*Error, error) {
	switch status {
	case stOK:
		if st.valueTooLarge {
			return &Error{Kind: KindOutputLimit, Message: fmt.Sprintf("result exceeds %d bytes", st.limits.MaxResultBytes)}, nil
		}
		return nil, nil
	case stSyntax:
		return &Error{Kind: KindSyntax, Message: st.errText, Stack: st.stack}, nil
	case stScript:
		return &Error{Kind: KindScript, Message: st.errText, Stack: st.stack}, nil
	case stStack:
		return &Error{Kind: KindStack, Message: st.errText, Stack: st.stack}, nil
	case stMemory:
		return &Error{Kind: KindMemory, Message: fmt.Sprintf("memory limit of %d bytes exceeded", st.limits.Memory)}, nil
	case stInterrupted:
		return st.timeoutError(), nil
	case stAborted:
		if st.abort != nil {
			return st.abort, nil
		}
		return &Error{Kind: KindBridgeLimit, Message: "aborted"}, nil
	}
	return nil, fmt.Errorf("sandbox: internal error (status %d): %s", status, st.errText)
}

func (st *runState) timeoutError() *Error {
	if st.ctx.Err() != nil {
		cause := context.Cause(st.ctx)
		return &Error{Kind: KindTimeout, Message: cause.Error(), cause: cause}
	}
	return &Error{Kind: KindTimeout, Message: fmt.Sprintf("JS execution time limit of %v exceeded", st.limits.Timeout), cause: ErrScriptTimeout}
}

// trapError — исход ловушки wasm err по флагам sb_flags и часам Go; nil —
// сбой движка без известной причины. Закрытие модуля по отмене контекста
// (CloseOnContextDone) — штатный обрыв, Trapped у него не ставится.
func (st *runState) trapError(flags uint32, err error) *Error {
	e := st.trapOutcome(flags)
	if e != nil {
		var exit *sys.ExitError
		e.Trapped = !errors.As(err, &exit)
	}
	return e
}

func (st *runState) trapOutcome(flags uint32) *Error {
	// Порядок тот же, что у result без ловушки: отмена контекста
	// вызывающего, обрыв от хоста, затем флаги в порядке status_from_flags
	// из csrc/sandbox.c — память, обрыв моста, срок.
	switch {
	case st.ctx.Err() != nil:
		return st.timeoutError()
	case st.abort != nil && st.abort.Kind == KindHostAbort:
		return st.abort
	case flags&flagOOM != 0:
		return &Error{Kind: KindMemory, Message: fmt.Sprintf("memory limit of %d bytes exceeded", st.limits.Memory)}
	case st.abort != nil:
		return st.abort
	case flags&flagTimedOut != 0 || st.jsTime() > st.limits.Timeout:
		return st.timeoutError()
	}
	return nil
}

// putUint64 пишет v в память модуля (little-endian).
func putUint64(mod api.Module, ptr uint32, v uint64) bool {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return mod.Memory().Write(ptr, b[:])
}
