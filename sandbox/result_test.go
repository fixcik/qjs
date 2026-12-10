package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tetratelabs/wazero/sys"
)

// Обрыв от хоста важнее кода sb_run: если после обрыва сработал срок или
// предел памяти, хост всё равно получает свою причину.
func TestHostAbortWinsOverStatus(t *testing.T) {
	cause := errors.New(strings.Repeat("y", 8<<10))
	for _, status := range []int32{stInterrupted, stMemory, stScript, stAborted} {
		st := &runState{ctx: context.Background(), req: &Request{}, limits: DefaultLimits, start: time.Now()}
		st.hostError(Abort(cause))
		_, err := st.result(status)
		var se *Error
		if !errors.As(err, &se) || se.Kind != KindHostAbort || !errors.Is(err, cause) {
			t.Fatalf("status %d: want host_abort with the cause, got %v", status, err)
		}
	}
}

// Срок JS и дедлайн контекста различимы через errors.Is.
func TestTimeoutCauses(t *testing.T) {
	st := &runState{ctx: context.Background(), req: &Request{}, limits: DefaultLimits}
	_, err := st.result(stInterrupted)
	if !errors.Is(err, ErrScriptTimeout) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("JS time limit: want ErrScriptTimeout only, got %v", err)
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	<-ctx.Done()
	st.ctx = ctx
	_, err = st.result(stInterrupted)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrScriptTimeout) {
		t.Fatalf("context deadline: want DeadlineExceeded only, got %v", err)
	}

	errStop := errors.New("operator stop")
	ctx, cancelCause := context.WithCancelCause(context.Background())
	cancelCause(errStop)
	st.ctx = ctx
	_, err = st.result(stScript)
	if !errors.Is(err, errStop) {
		t.Fatalf("want context.Cause, got %v", err)
	}
}

func TestLogLimits(t *testing.T) {
	st := &runState{limits: Limits{MaxLogBytes: 10}}
	for i := 0; i < 100; i++ {
		st.log(nil)
	}
	if len(st.logs) != 10 || !st.logsTruncated {
		t.Fatalf("empty lines must cost a byte: %d lines, truncated=%v", len(st.logs), st.logsTruncated)
	}

	st = &runState{limits: Limits{MaxLogBytes: 6}}
	st.log([]byte("жжжж")) // 8 байт, места под текст — 5
	if st.logs[0] != "жж" || !st.logsTruncated {
		t.Fatalf("want truncation on a rune boundary, got %q", st.logs[0])
	}

	st = &runState{limits: Limits{MaxLogBytes: NoLog}}
	st.log([]byte("x"))
	if len(st.logs) != 0 || !st.logsTruncated {
		t.Fatalf("NoLog must keep nothing: %q", st.logs)
	}
}

func TestClipKeepsUTF8(t *testing.T) {
	s := clip([]byte(strings.Repeat("я", maxErrorText)))
	if len(s) != maxErrorText || !strings.HasSuffix(s, "я") {
		t.Fatalf("clip broke UTF-8: len %d", len(s))
	}
	s = clip([]byte("a" + strings.Repeat("я", maxErrorText)))
	if len(s) != maxErrorText-1 {
		t.Fatalf("want the partial rune dropped, len %d", len(s))
	}
}

// Проверки моста в Go не полагаются на C: после обрыва, по истечении срока
// и для тула вне Request.Tools Host.Call не вызывается.
func TestBridgeGuardsSkipHostCall(t *testing.T) {
	var calls int
	host := HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`1`), nil
	})
	newState := func() *runState {
		return &runState{ctx: context.Background(), req: &Request{Tools: []string{"x"}, Host: host}, limits: DefaultLimits, start: time.Now()}
	}

	st := newState()
	st.abort = &Error{Kind: KindHostAbort, Message: "earlier"}
	if code, _ := st.call("x", []byte("null")); code != bridgeAbort {
		t.Fatalf("after an abort: want bridgeAbort, got %d", code)
	}

	st = newState()
	st.start = time.Now().Add(-time.Hour)
	if code, _ := st.call("x", []byte("null")); code != bridgeAbort || st.abort == nil || st.abort.Kind != KindTimeout {
		t.Fatalf("after the deadline: want a timeout abort, got %d %v", code, st.abort)
	}

	st = newState()
	if code, _ := st.call("y", []byte("null")); code != bridgeAbort || st.abort == nil || st.abort.Kind != KindHostAbort {
		t.Fatalf("unknown tool: want a host abort, got %d %v", code, st.abort)
	}

	if calls != 0 {
		t.Fatalf("Host.Call ran %d times", calls)
	}
	if code, _ := newState().call("x", []byte("null")); code != bridgeOK || calls != 1 {
		t.Fatalf("a normal call must reach the host: code %d, calls %d", code, calls)
	}
}

// Ловушка wasm при поднятом флаге предела — исход этого предела, а не сбой
// движка; без флагов и без истёкшего срока — сбой движка.
func TestTrapClassification(t *testing.T) {
	newState := func() *runState {
		return &runState{ctx: context.Background(), req: &Request{}, limits: DefaultLimits, start: time.Now()}
	}
	trap := errors.New("wasm error: unreachable")
	if e := newState().trapError(flagOOM, trap); e == nil || e.Kind != KindMemory {
		t.Fatalf("oom flag: want memory, got %v", e)
	}
	if e := newState().trapError(flagTimedOut, trap); e == nil || e.Kind != KindTimeout {
		t.Fatalf("deadline flag: want timeout, got %v", e)
	}
	late := newState()
	late.start = time.Now().Add(-2 * DefaultLimits.Timeout)
	if e := late.trapError(0, trap); e == nil || e.Kind != KindTimeout {
		t.Fatalf("expired budget: want timeout, got %v", e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := newState()
	cancelled.ctx = ctx
	if e := cancelled.trapError(flagOOM, trap); e == nil || e.Kind != KindTimeout || !errors.Is(e, context.Canceled) {
		t.Fatalf("cancelled: want timeout with context.Canceled, got %v", e)
	}
	aborted := newState()
	aborted.hostError(errors.New("stop"))
	if e := aborted.trapError(flagAborted, trap); e == nil || e.Kind != KindHostAbort {
		t.Fatalf("host abort: want host_abort, got %v", e)
	}
	if e := newState().trapError(0, trap); e != nil {
		t.Fatalf("no flags: want an engine failure, got %v", e)
	}
	if e := newState().trapError(flagTimedOut, trap); !e.Trapped {
		t.Fatal("a trap outcome must be marked Trapped")
	}
	closed := newState()
	closed.ctx = ctx
	if e := closed.trapError(0, sys.NewExitError(sys.ExitCodeContextCanceled)); e == nil || e.Trapped {
		t.Fatalf("closing on a cancelled context is not a trap: %+v", e)
	}
	// Тот же порядок, что без ловушки: обрыв от хоста важнее памяти, память
	// важнее предела моста.
	hostAbort := newState()
	hostAbort.hostError(errors.New("stop"))
	if e := hostAbort.trapError(flagOOM|flagAborted, trap); e == nil || e.Kind != KindHostAbort {
		t.Fatalf("host abort with oom: want host_abort, got %v", e)
	}
	bridge := newState()
	bridge.abort = &Error{Kind: KindBridgeLimit, Message: "too many calls"}
	if e := bridge.trapError(flagOOM|flagAborted, trap); e == nil || e.Kind != KindMemory {
		t.Fatalf("bridge limit with oom: want memory, got %v", e)
	}
	if e := bridge.trapError(flagAborted, trap); e == nil || e.Kind != KindBridgeLimit {
		t.Fatalf("bridge limit: want bridge_limit, got %v", e)
	}
}
