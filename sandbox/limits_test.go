package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// Ключевое свойство: бесконечный цикл останавливается обработчиком
// прерываний QuickJS, без WithCloseOnContextDone у wazero.
func TestInfiniteLoopStopsAtDeadline(t *testing.T) {
	for _, src := range []string{
		`while (true) {}`,
		`for (;;) { try { while (true) {} } catch (e) {} }`,
		`/(a+)+$/.test("a".repeat(40) + "b")`,
		`(async () => { for (;;) await null })()`,
	} {
		t.Run(src, func(t *testing.T) {
			start := time.Now()
			_, err := run(t, sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: 50 * time.Millisecond}})
			wantKind(t, err, sandbox.KindTimeout)
			if el := time.Since(start); el > 5*time.Second {
				t.Fatalf("loop stopped after %v, the deadline was 50ms", el)
			}
		})
	}
}

// Встроенные функции на C не зовут обработчик прерываний; срок для них
// проверяется при выделении памяти. Без этого JSON.stringify ниже идёт
// около двух секунд после истечения срока.
func TestDeadlineStopsLongNativeCalls(t *testing.T) {
	for _, src := range []string{
		`JSON.stringify(new Array(4e6).fill({a: 1})).length`,
		`new Array(4e6).fill("abc").join(",").length`,
	} {
		t.Run(src, func(t *testing.T) {
			const timeout = 20 * time.Millisecond
			start := time.Now()
			_, err := run(t, sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: timeout, Memory: 100 << 20}})
			wantKind(t, err, sandbox.KindTimeout)
			if el := time.Since(start); el > 5*time.Second {
				t.Fatalf("native call stopped %v after start, the deadline was %v", el, timeout)
			}
		})
	}
}

// Цикл тяжёлых встроенных вызовов без выделения памяти: без платы тиками
// за вызов функции на C обработчик прерываний срабатывает через минуты.
func TestDeadlineStopsLoopOfNativeCalls(t *testing.T) {
	const timeout = 20 * time.Millisecond
	start := time.Now()
	_, err := run(t, sandbox.Request{
		Source: `const a = new Float64Array(4e6); for (;;) { a.reverse(); a.sort() }`,
		Limits: sandbox.Limits{Timeout: timeout, Memory: 64 << 20},
	})
	wantKind(t, err, sandbox.KindTimeout)
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("stopped %v after start, the deadline was %v", el, timeout)
	}
}

func TestCancelledContextIsTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := testEngine.Run(ctx, sandbox.Request{Source: `1`})
	wantKind(t, err, sandbox.KindTimeout)
	if !errors.Is(err, context.Canceled) || res.Error != err {
		t.Fatalf("want context.Canceled in both results, got %v / %v", err, res.Error)
	}
}

// Limits.Timeout ограничивает время исполнения JS: ожидание хоста не
// считается, даже если по стене запуск идёт дольше срока.
func TestTimeoutExcludesHostCallTime(t *testing.T) {
	// Срок с запасом: JS-часть скрипта — микросекунды, но на медленном CI с -race
	// её не должно хватить до срока.
	const timeout = 300 * time.Millisecond
	slow := sandbox.HostFunc(func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
		// Медленный тул: ответ приходит позже срока скрипта.
		select {
		case <-time.After(timeout):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return json.RawMessage(`1`), nil
	})
	res, err := run(t, sandbox.Request{
		Source: `let n = 0; for (let i = 0; i < 3; i++) n += tools.slow(); n`,
		Tools:  []string{"slow"},
		Host:   slow,
		Limits: sandbox.Limits{Timeout: timeout},
	})
	if err != nil {
		t.Fatalf("slow host must not count towards the JS time limit: %v", err)
	}
	if string(res.Value) != "3" {
		t.Fatalf("unexpected result %s", res.Value)
	}
	u := res.Usage
	if u.Duration <= timeout || u.BridgeDuration < 3*timeout || u.JSDuration >= timeout || u.JSDuration+u.BridgeDuration != u.Duration {
		t.Fatalf("want wall time over the limit and JS time under it, got %+v", u)
	}

	// Бесконечный цикл после медленного тула всё равно останавливается.
	_, err = run(t, sandbox.Request{
		Source: `tools.slow(); while (true) {}`,
		Tools:  []string{"slow"},
		Host:   slow,
		Limits: sandbox.Limits{Timeout: timeout},
	})
	wantKind(t, err, sandbox.KindTimeout)
}

// Отмена контекста во время Host.Call завершает запуск сразу, даже если
// скрипт перехватывает исключение тула: следующий же опрос прерываний
// (после вызова функции на C он происходит на ближайшем вызове) видит отмену.
func TestCancelDuringHostCallReturnsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	var afterCalled bool
	blocking := sandbox.HostFunc(func(ctx context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
		if name == "after" {
			afterCalled = true
			return json.RawMessage(`null`), nil
		}
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	done := make(chan error, 1)
	go func() {
		_, err := testEngine.Run(ctx, sandbox.Request{
			Source: `try { tools.wait() } catch (e) {} tools.after(); for (;;) {}`,
			Tools:  []string{"wait", "after"},
			Host:   blocking,
			Limits: sandbox.Limits{Timeout: time.Hour},
		})
		done <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		wantKind(t, err, sandbox.KindTimeout)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled cause, got %v", err)
		}
		if afterCalled {
			t.Fatal("the script reached the next tool call after cancel")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return within 10s after cancel")
	}
}

func TestInfiniteLoopStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		close(started)
		return json.RawMessage("null"), nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := testEngine.Run(ctx, sandbox.Request{
			Source: `tools.ready(); while (true) {}`,
			Tools:  []string{"ready"},
			Host:   host,
			Limits: sandbox.Limits{Timeout: time.Hour},
		})
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		wantKind(t, err, sandbox.KindTimeout)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled cause, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("script did not stop within 10s after cancel")
	}
}

func TestMemoryLimit(t *testing.T) {
	for _, src := range []string{
		`let a = []; for (;;) a.push(new Array(1e5).fill(1))`,
		`let s = "x"; for (;;) s += s`,
		// Перехват исключения не даёт продолжить после отказа по памяти.
		`let a = []; for (;;) { try { a.push(new Array(1e5).fill(1)) } catch (e) {} }`,
	} {
		t.Run(src, func(t *testing.T) {
			res, err := run(t, sandbox.Request{Source: src, Limits: sandbox.Limits{Memory: 8 << 20, Timeout: 10 * time.Second}})
			wantKind(t, err, sandbox.KindMemory)
			if res.Usage.PeakMemoryBytes == 0 || res.Usage.PeakMemoryBytes > 8<<20 {
				t.Fatalf("peak memory %d outside (0, 8MiB]", res.Usage.PeakMemoryBytes)
			}
		})
	}
	// Экземпляр после отказа жив.
	res := mustOK(t, sandbox.Request{Source: `1 + 1`})
	if string(res.Value) != "2" {
		t.Fatalf("next run broken: %s", res.Value)
	}
}

func TestStackLimitGivesRangeErrorNotTrap(t *testing.T) {
	sources := []string{
		`function f() { return f() + 1 } f()`,
		`function g(n) { return [n].map(x => g(x + 1)) } g(0)`,
		`const o = { get x() { return this.x } }; o.x`,
		`const p = new Proxy({}, { get(t, k, r) { return r[k] } }); p.x`,
		`const o = { toString() { return "" + this } }; String(o)`,
		`function h() { return JSON.stringify({ toJSON: h }) } h()`,
		`JSON.parse("[".repeat(100000) + "]".repeat(100000))`,
		`eval("(".repeat(100000) + "1" + ")".repeat(100000))`,
	}
	// И с пределом по умолчанию, и с наибольшим допустимым: теневой стек
	// и стек wazero не должны кончиться раньше проверки QuickJS.
	for _, stack := range []uint32{0, sandbox.MaxStackBytes} {
		for _, src := range sources {
			t.Run(fmt.Sprintf("%d/%s", stack, src[:min(len(src), 30)]), func(t *testing.T) {
				_, err := run(t, sandbox.Request{Source: src, Limits: sandbox.Limits{StackBytes: stack}})
				se := wantKind(t, err, sandbox.KindStack)
				if !strings.Contains(se.Message, "Maximum call stack size exceeded") {
					t.Fatalf("unexpected message %q", se.Message)
				}
			})
		}
	}
	// Перехваченное переполнение — обычное исключение JS.
	res := mustOK(t, sandbox.Request{Source: `function f() { return f() } try { f() } catch (e) { e instanceof RangeError }`})
	if string(res.Value) != "true" {
		t.Fatalf("caught overflow: %s", res.Value)
	}
}

// Движок регулярных выражений проверяет стек сам и бросает SyntaxError
// "stack overflow": это обычное исключение скрипта, не ловушка wasm.
func TestRegExpStackOverflowIsScriptError(t *testing.T) {
	_, err := run(t, sandbox.Request{Source: `new RegExp("(?:".repeat(50000) + "a" + ")".repeat(50000)).test("a")`})
	se := wantKind(t, err, sandbox.KindScript)
	if !strings.Contains(se.Message, "stack overflow") {
		t.Fatalf("unexpected message %q", se.Message)
	}
}

func TestStackLimitIsValidated(t *testing.T) {
	_, err := run(t, sandbox.Request{Source: `1`, Limits: sandbox.Limits{StackBytes: 64 << 20}})
	var se *sandbox.Error
	if err == nil || errors.As(err, &se) {
		t.Fatalf("want request error, got %v", err)
	}
}
