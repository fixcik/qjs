package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/fixcik/qjs/sandbox"
)

func TestBridgeCall(t *testing.T) {
	var gotName string
	var gotArgs json.RawMessage
	host := sandbox.HostFunc(func(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		gotName, gotArgs = name, args
		return json.RawMessage(`{"issues":[{"key":"A-1"}]}`), nil
	})
	res := mustOK(t, sandbox.Request{
		Source: `const r = tools.search({q: "x", n: 2}); r.issues[0].key`,
		Tools:  []string{"search"},
		Host:   host,
	})
	if string(res.Value) != `"A-1"` {
		t.Fatalf("unexpected result %s", res.Value)
	}
	if gotName != "search" || string(gotArgs) != `{"q":"x","n":2}` {
		t.Fatalf("host got %q %s", gotName, gotArgs)
	}
	if res.Usage.BridgeCalls != 1 {
		t.Fatalf("want 1 bridge call, got %d", res.Usage.BridgeCalls)
	}
}

func TestBridgeNoArgsIsNull(t *testing.T) {
	var got string
	host := sandbox.HostFunc(func(_ context.Context, _ string, args json.RawMessage) (json.RawMessage, error) {
		got = string(args)
		return json.RawMessage(`1`), nil
	})
	mustOK(t, sandbox.Request{Source: `tools.ping()`, Tools: []string{"ping"}, Host: host})
	if got != "null" {
		t.Fatalf("want null args, got %q", got)
	}
}

func TestUnknownToolIsTypeError(t *testing.T) {
	_, err := run(t, sandbox.Request{Source: `tools.nope()`, Tools: []string{"search"}, Host: sandbox.HostFunc(nil)})
	se := wantKind(t, err, sandbox.KindScript)
	if !strings.Contains(se.Message, "TypeError") {
		t.Fatalf("unexpected message %q", se.Message)
	}
}

func TestHostErrorBecomesCatchableException(t *testing.T) {
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, &sandbox.ToolError{Code: "not_found", Message: "tool failed: 404"}
	})
	res := mustOK(t, sandbox.Request{
		Source: `try { tools.get({}) } catch (e) { (e instanceof Error) + ":" + e.message + ":" + e.code }`,
		Tools:  []string{"get"},
		Host:   host,
	})
	if string(res.Value) != `"true:tool failed: 404:not_found"` {
		t.Fatalf("unexpected result %s", res.Value)
	}

	_, err := run(t, sandbox.Request{Source: `tools.get({})`, Tools: []string{"get"}, Host: host})
	se := wantKind(t, err, sandbox.KindScript)
	if !strings.Contains(se.Message, "tool failed: 404") {
		t.Fatalf("unexpected message %q", se.Message)
	}
}

func TestHostInvalidJSONIsScriptError(t *testing.T) {
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{not json`), nil
	})
	_, err := run(t, sandbox.Request{Source: `tools.get()`, Tools: []string{"get"}, Host: host})
	wantKind(t, err, sandbox.KindScript)
}

func TestBridgeLimits(t *testing.T) {
	echo := sandbox.HostFunc(func(_ context.Context, _ string, args json.RawMessage) (json.RawMessage, error) {
		return args, nil
	})
	big := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`"` + strings.Repeat("x", 2000) + `"`), nil
	})
	cases := []struct {
		name   string
		source string
		host   sandbox.Host
		limits sandbox.Limits
	}{
		{"calls", `for (;;) tools.t(1)`, echo, sandbox.Limits{MaxBridgeCalls: 3}},
		// Перехват не помогает: превышение завершает запуск.
		{"calls caught", `for (let i = 0; i < 10; i++) { try { tools.t(1) } catch (e) {} } "done"`, echo, sandbox.Limits{MaxBridgeCalls: 3}},
		{"args size", `tools.t("x".repeat(2000))`, echo, sandbox.Limits{MaxBridgeArgBytes: 1000}},
		{"result size", `tools.t(1)`, big, sandbox.Limits{MaxBridgeResultBytes: 1000}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := run(t, sandbox.Request{Source: c.source, Tools: []string{"t"}, Host: c.host, Limits: c.limits})
			wantKind(t, err, sandbox.KindBridgeLimit)
			if c.limits.MaxBridgeCalls > 0 && res.Usage.BridgeCalls != c.limits.MaxBridgeCalls {
				t.Fatalf("want %d served calls, got %d", c.limits.MaxBridgeCalls, res.Usage.BridgeCalls)
			}
		})
	}
}

// journal записывает ответы хоста и умеет отдавать их повторно.
type journal struct {
	mu      sync.Mutex
	entries []journalEntry
	next    int
}

type journalEntry struct {
	Name, Args string
	Result     json.RawMessage
	Err        string
}

func (j *journal) recorder(live sandbox.Host) sandbox.Host {
	return sandbox.HostFunc(func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		res, err := live.Call(ctx, name, args)
		e := journalEntry{Name: name, Args: string(args), Result: res}
		var te *sandbox.ToolError
		if errors.As(err, &te) {
			e.Err = te.Message
		}
		j.mu.Lock()
		j.entries = append(j.entries, e)
		j.mu.Unlock()
		return res, err
	})
}

func (j *journal) replayer() sandbox.Host {
	return sandbox.HostFunc(func(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.next >= len(j.entries) {
			return nil, fmt.Errorf("replay: unexpected call %s", name)
		}
		e := j.entries[j.next]
		j.next++
		if e.Name != name || e.Args != string(args) {
			return nil, fmt.Errorf("replay: diverged at call %d: %s(%s)", j.next, name, args)
		}
		if e.Err != "" {
			return nil, &sandbox.ToolError{Code: "busy", Message: e.Err}
		}
		return e.Result, nil
	})
}

func TestReplayFromJournalGivesSameResult(t *testing.T) {
	calls := 0
	live := sandbox.HostFunc(func(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		calls++
		if calls == 2 {
			return nil, &sandbox.ToolError{Code: "busy", Message: "transient"}
		}
		return json.RawMessage(fmt.Sprintf(`{"n":%d,"echo":%s}`, calls*10, args)), nil
	})
	req := sandbox.Request{
		Source: `const out = [];
			for (let i = 0; i < 3; i++) {
				try { out.push(tools.fetch({i, r: Math.random()}).n) } catch (e) { out.push(e.message) }
			}
			console.log("at", Date.now());
			out`,
		Tools: []string{"fetch"},
		Seed:  42,
	}
	var j journal
	req.Host = j.recorder(live)
	first := mustOK(t, req)

	req.Host = j.replayer()
	second := mustOK(t, req)

	if string(first.Value) != string(second.Value) || strings.Join(first.Logs, "\n") != strings.Join(second.Logs, "\n") {
		t.Fatalf("replay differs:\n%s %q\n%s %q", first.Value, first.Logs, second.Value, second.Logs)
	}
	if string(first.Value) != `[10,"transient",30]` {
		t.Fatalf("unexpected result %s", first.Value)
	}
	if j.next != len(j.entries) {
		t.Fatalf("replay used %d of %d entries", j.next, len(j.entries))
	}
}

// Три исхода Host.Call: результат, перехватываемая ошибка тула и обрыв,
// который скрипт перехватить не может.
func TestHostAbortCannotBeCaught(t *testing.T) {
	errDown := errors.New("upstream is down")
	calls := 0
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		calls++
		return nil, sandbox.Abort(errDown)
	})
	res, err := run(t, sandbox.Request{
		Source: `for (let i = 0; i < 5; i++) { try { tools.x() } catch (e) {} } "survived"`,
		Tools:  []string{"x"},
		Host:   host,
	})
	se := wantKind(t, err, sandbox.KindHostAbort)
	if !errors.Is(err, errDown) || se.Message != "upstream is down" {
		t.Fatalf("want the host error as the cause, got %v", err)
	}
	if calls != 1 || res.Value != nil {
		t.Fatalf("script continued after abort: calls=%d value=%s", calls, res.Value)
	}
}

// Любая ошибка хоста, кроме *ToolError, — обрыв, даже без Abort.
func TestPlainHostErrorIsAbort(t *testing.T) {
	errDown := errors.New("upstream is down")
	var logged bool
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, fmt.Errorf("wrapped: %w", errDown)
	})
	res, err := run(t, sandbox.Request{
		Source: `try { tools.x() } catch (e) { console.log("caught") } "survived"`,
		Tools:  []string{"x"},
		Host:   host,
	})
	wantKind(t, err, sandbox.KindHostAbort)
	logged = len(res.Logs) > 0
	if !errors.Is(err, errDown) || logged {
		t.Fatalf("want an uncaught abort with the host cause, got %v, logs %q", err, res.Logs)
	}
}

// Обрыв не перехватывается: catch не выполняется (рубеж — неперехватываемая
// ошибка в самом мосте, а не проверка итога в конце).
func TestBridgeLimitIsNotCaught(t *testing.T) {
	echo := sandbox.HostFunc(func(_ context.Context, _ string, args json.RawMessage) (json.RawMessage, error) {
		return args, nil
	})
	res, err := run(t, sandbox.Request{
		Source: `tools.t(1); try { tools.t(2) } catch (e) { console.log("caught") } 0`,
		Tools:  []string{"t"},
		Host:   echo,
		Limits: sandbox.Limits{MaxBridgeCalls: 1},
	})
	wantKind(t, err, sandbox.KindBridgeLimit)
	if len(res.Logs) != 0 {
		t.Fatalf("catch block ran after the bridge limit: %q", res.Logs)
	}

	// Тело catch без вызовов функций на C, которое иначе упёрлось бы в предел
	// памяти и сменило итог на memory.
	_, err = run(t, sandbox.Request{
		Source: `tools.t(1); try { tools.t(2) } catch (e) { let a = [1]; for (;;) a = [...a, ...a] } 0`,
		Tools:  []string{"t"},
		Host:   echo,
		Limits: sandbox.Limits{MaxBridgeCalls: 1, Memory: 1 << 20},
	})
	wantKind(t, err, sandbox.KindBridgeLimit)
}

// Причина обрыва сохраняется, даже если одновременно сработал предел
// памяти или истёк срок.
func TestHostAbortCauseSurvivesOtherLimits(t *testing.T) {
	big := errors.New(strings.Repeat("x", 300<<10))
	_, err := run(t, sandbox.Request{
		Source: `tools.x()`,
		Tools:  []string{"x"},
		Host: sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			return nil, sandbox.Abort(big)
		}),
		Limits: sandbox.Limits{Memory: sandbox.MinMemory},
	})
	wantKind(t, err, sandbox.KindHostAbort)
	if !errors.Is(err, big) {
		t.Fatalf("lost the abort cause under the memory limit: %v", err)
	}

}

func TestToolErrorIsTrimmedToUTF8Boundary(t *testing.T) {
	msg := strings.Repeat("ж", 50<<10) // 100 КиБ кириллицы
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, &sandbox.ToolError{Code: "big", Message: msg}
	})
	res := mustOK(t, sandbox.Request{
		Source: `try { tools.x() } catch (e) { [e.message.length, e.message.endsWith("ж"), e.code] }`,
		Tools:  []string{"x"},
		Host:   host,
		Limits: sandbox.Limits{Memory: 4 << 20},
	})
	if string(res.Value) != `[8192,true,"big"]` {
		t.Fatalf("want 16 KiB of whole runes, got %s", res.Value)
	}

	huge := strings.Repeat("e", 50<<20)
	host = sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, &sandbox.ToolError{Message: huge}
	})
	res = mustOK(t, sandbox.Request{
		Source: `try { tools.x() } catch (e) { e.message.length }`,
		Tools:  []string{"x"},
		Host:   host,
		Limits: sandbox.Limits{Memory: 4 << 20},
	})
	if string(res.Value) != "16384" {
		t.Fatalf("want a 16 KiB message, got %s", res.Value)
	}
}

// Отмена контекста во время Host.Call без try/catch — timeout с причиной
// отмены, а не ошибка скрипта.
func TestCancelDuringHostCallWithoutCatch(t *testing.T) {
	for _, src := range []string{`tools.x()`, `tools.x(); for (;;) {}`, `const r = tools.x(); r`} {
		t.Run(src, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			host := sandbox.HostFunc(func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
				cancel()
				<-ctx.Done()
				return nil, ctx.Err()
			})
			_, err := testEngine.Run(ctx, sandbox.Request{Source: src, Tools: []string{"x"}, Host: host})
			wantKind(t, err, sandbox.KindTimeout)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("want context.Canceled cause, got %v", err)
			}
		})
	}
}
