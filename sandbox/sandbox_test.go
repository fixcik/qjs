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

// testEngine — общий движок пакета: компиляция модуля — сотни миллисекунд.
var testEngine = func() *sandbox.Engine {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{})
	if err != nil {
		panic(err)
	}
	return e
}()

func run(t *testing.T, req sandbox.Request) (sandbox.Result, error) {
	t.Helper()
	return testEngine.Run(context.Background(), req)
}

func mustOK(t *testing.T, req sandbox.Request) sandbox.Result {
	t.Helper()
	res, err := run(t, req)
	if err != nil {
		t.Fatalf("Run(%q) error: %v", req.Source, err)
	}
	return res
}

func wantKind(t *testing.T, err error, kind sandbox.ErrorKind) *sandbox.Error {
	t.Helper()
	var se *sandbox.Error
	if !errors.As(err, &se) {
		t.Fatalf("want *sandbox.Error of kind %q, got %v", kind, err)
	}
	if se.Kind != kind {
		t.Fatalf("want kind %q, got %q (%s)", kind, se.Kind, se.Message)
	}
	if se.Trapped {
		t.Fatalf("kind %q came from a wasm trap: %s", kind, se.Message)
	}
	return se
}

func TestResultIsJSONOfLastExpression(t *testing.T) {
	res := mustOK(t, sandbox.Request{
		Source: `const xs = input.items.map(x => x * 2); ({sum: xs.reduce((a, b) => a + b, 0), xs})`,
		Input:  json.RawMessage(`{"items":[1,2,3]}`),
	})
	if got := string(res.Value); got != `{"sum":12,"xs":[2,4,6]}` {
		t.Fatalf("unexpected result %s", got)
	}
	if res.Error != nil {
		t.Fatalf("unexpected Result.Error %v", res.Error)
	}
}

func TestUndefinedResultIsNull(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `let x = 1;`})
	if string(res.Value) != "null" {
		t.Fatalf("want null, got %s", res.Value)
	}
}

func TestResolvedPromiseIsAwaited(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `(async () => { const v = await Promise.resolve(41); return v + 1 })()`})
	if string(res.Value) != "42" {
		t.Fatalf("want 42, got %s", res.Value)
	}
}

func TestErrorKinds(t *testing.T) {
	cases := []struct {
		name   string
		source string
		kind   sandbox.ErrorKind
		msg    string
	}{
		{"syntax", `let = ;`, sandbox.KindSyntax, "SyntaxError"},
		{"throw", `function f() { throw new TypeError("boom") } f()`, sandbox.KindScript, "TypeError: boom"},
		{"throw string", `throw "plain"`, sandbox.KindScript, "plain"},
		{"rejected promise", `Promise.reject(new Error("nope"))`, sandbox.KindScript, "Error: nope"},
		{"unserializable result", `10n`, sandbox.KindScript, "BigInt"},
		{"pending promise", `new Promise(() => {})`, sandbox.KindScript, "never settles"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := run(t, sandbox.Request{Source: c.source})
			se := wantKind(t, err, c.kind)
			if !strings.Contains(se.Message, c.msg) {
				t.Fatalf("message %q does not contain %q", se.Message, c.msg)
			}
			if res.Error != se {
				t.Fatalf("Result.Error must be the returned error")
			}
			if res.Value != nil {
				t.Fatalf("Value must be empty on error, got %s", res.Value)
			}
		})
	}
}

func TestScriptErrorHasStack(t *testing.T) {
	_, err := run(t, sandbox.Request{Source: "function inner() { throw new Error('x') }\ninner()"})
	se := wantKind(t, err, sandbox.KindScript)
	if !strings.Contains(se.Stack, "inner") {
		t.Fatalf("stack %q does not mention inner", se.Stack)
	}
}

func TestInvalidInputIsRejectedBeforeRun(t *testing.T) {
	_, err := run(t, sandbox.Request{Source: `1`, Input: json.RawMessage(`{bad`)})
	var se *sandbox.Error
	if err == nil || errors.As(err, &se) {
		t.Fatalf("want plain request error, got %v", err)
	}
}

func TestOutputLimit(t *testing.T) {
	_, err := run(t, sandbox.Request{
		Source: `"x".repeat(2000)`,
		Limits: sandbox.Limits{MaxResultBytes: 1000},
	})
	wantKind(t, err, sandbox.KindOutputLimit)
}

func TestConsoleLogIsCapturedAndTruncated(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `console.log("a", 1, {b: [2]}, undefined); 0`})
	if len(res.Logs) != 1 || res.Logs[0] != `a 1 {"b":[2]} undefined` {
		t.Fatalf("unexpected logs %q", res.Logs)
	}

	res = mustOK(t, sandbox.Request{
		Source: `for (let i = 0; i < 100; i++) console.log("0123456789"); 0`,
		Limits: sandbox.Limits{MaxLogBytes: 55},
	})
	total := 0
	for _, l := range res.Logs {
		total += len(l)
	}
	if !res.LogsTruncated || total > 55 || total < 50 {
		t.Fatalf("want truncated logs of ~55 bytes, got truncated=%v total=%d", res.LogsTruncated, total)
	}
}

func TestEvalAndFunctionWorkInsideTheSandbox(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `eval("1 + 1") + new Function("return 40")()`})
	if string(res.Value) != "42" {
		t.Fatalf("want 42, got %s", res.Value)
	}
}

func TestHostCapabilitiesAreAbsent(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `[
		typeof std, typeof os, typeof require, typeof fetch, typeof setTimeout,
		typeof XMLHttpRequest, typeof WebAssembly, typeof performance,
		typeof WeakRef, typeof FinalizationRegistry, typeof process, typeof scriptArgs,
		typeof print, typeof bjson, typeof navigator, typeof gc
	]`})
	var types []string
	if err := json.Unmarshal(res.Value, &types); err != nil {
		t.Fatal(err)
	}
	for i, ty := range types {
		if ty != "undefined" {
			t.Errorf("global #%d is %q, want undefined", i, ty)
		}
	}
}

func TestImportIsUnavailable(t *testing.T) {
	for _, src := range []string{
		`import("qjs:std")`,
		`import("qjs:os")`,
		`import("./x.js")`,
	} {
		_, err := run(t, sandbox.Request{Source: src})
		wantKind(t, err, sandbox.KindScript)
	}
	_, err := run(t, sandbox.Request{Source: `import * as std from "qjs:std"; 1`})
	wantKind(t, err, sandbox.KindSyntax)
}

func TestClockAndRandomAreDeterministic(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 6_000_000, time.UTC)
	src := `[Date.now(), new Date().toISOString(), Math.random(), Math.random()]`
	a := mustOK(t, sandbox.Request{Source: src, Now: now, Seed: 7})
	b := mustOK(t, sandbox.Request{Source: src, Now: now, Seed: 7})
	c := mustOK(t, sandbox.Request{Source: src, Now: now, Seed: 8})
	if string(a.Value) != string(b.Value) {
		t.Fatalf("same seed differs: %s vs %s", a.Value, b.Value)
	}
	if string(a.Value) == string(c.Value) {
		t.Fatalf("different seed gives the same sequence: %s", a.Value)
	}
	want := fmt.Sprintf(`[%d,"2026-01-02T03:04:05.006Z",`, now.UnixMilli())
	if !strings.HasPrefix(string(a.Value), want) {
		t.Fatalf("clock: got %s, want prefix %s", a.Value, want)
	}
	var vals []any
	_ = json.Unmarshal(a.Value, &vals)
	for _, v := range vals[2:] {
		f := v.(float64)
		if f < 0 || f >= 1 {
			t.Fatalf("Math.random out of range: %v", f)
		}
	}
}

func TestStateDoesNotLeakBetweenRuns(t *testing.T) {
	mustOK(t, sandbox.Request{Source: `globalThis.leak = 1; Object.prototype.polluted = 2; 0`})
	res := mustOK(t, sandbox.Request{Source: `[typeof leak, ({}).polluted === undefined]`})
	if string(res.Value) != `["undefined",true]` {
		t.Fatalf("state leaked between runs: %s", res.Value)
	}
}
