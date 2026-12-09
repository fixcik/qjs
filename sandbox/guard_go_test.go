package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// После исхода, при котором куча могла остаться в неожиданном состоянии
// (память, срок, отказ выделения, обрыв), экземпляр не возвращается в пул.
func TestInstanceIsClosedAfterLimitOutcomes(t *testing.T) {
	stop := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("stop")
	})
	for _, c := range []struct {
		name string
		req  sandbox.Request
	}{
		{"memory", sandbox.Request{Source: `"a".repeat(2**28).length`, Limits: sandbox.Limits{Memory: 16 << 20}}},
		{"caught memory refusal", sandbox.Request{Source: `try { "a".repeat(2**28).length } catch (e) {} 1`, Limits: sandbox.Limits{Memory: 16 << 20}}},
		{"timeout", sandbox.Request{Source: `for (;;) {}`, Limits: sandbox.Limits{Timeout: 30 * time.Millisecond}}},
		{"host abort", sandbox.Request{Source: `tools.x()`, Tools: []string{"x"}, Host: stop}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close(context.Background())
			_, _ = e.Run(context.Background(), c.req)
			if _, err := e.Run(context.Background(), sandbox.Request{Source: `1`}); err != nil {
				t.Fatal(err)
			}
			if n := sandbox.InstancesCreated(e); n != 2 {
				t.Fatalf("the instance must be closed after %s, %d instances were created", c.name, n)
			}
		})
	}
	// Обычные исходы, включая исключение скрипта, экземпляр сохраняют.
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	for _, src := range []string{`1`, `throw new Error("x")`, `(`, `2`} {
		_, _ = e.Run(context.Background(), sandbox.Request{Source: src})
	}
	if n := sandbox.InstancesCreated(e); n != 1 {
		t.Fatalf("ordinary outcomes must reuse the instance, %d were created", n)
	}
}

type panickingError struct{ p *int }

func (e *panickingError) Error() string { return strings.Repeat("x", *e.p) }

// Error() ошибки хоста тоже чужой код: паника в нём — обрыв с нейтральным
// текстом, а не сбой движка.
func TestHostErrorWithPanickingMessage(t *testing.T) {
	var typedNil *panickingError
	for name, hostErr := range map[string]error{
		"typed nil":        typedNil,
		"Abort(typed nil)": sandbox.Abort(typedNil),
		"nil field":        &panickingError{},
	} {
		t.Run(name, func(t *testing.T) {
			host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				return nil, hostErr
			})
			_, err := run(t, sandbox.Request{Source: `try { tools.x() } catch (e) {} 1`, Tools: []string{"x"}, Host: host})
			se := wantKind(t, err, sandbox.KindHostAbort)
			if strings.Contains(se.Message, "goroutine") || strings.Contains(se.Message, "runtime error") {
				t.Fatalf("message leaks the panic: %q", se.Message)
			}
			var hp *sandbox.HostPanicError
			if !errors.As(err, &hp) {
				t.Fatalf("want *HostPanicError as the cause, got %v", err)
			}
		})
	}
}

func TestSourceSizeLimit(t *testing.T) {
	src := "1" + strings.Repeat(" ", 2<<20)
	_, err := run(t, sandbox.Request{Source: src})
	wantKind(t, err, sandbox.KindSourceLimit)
	mustOK(t, sandbox.Request{Source: src, Limits: sandbox.Limits{MaxSourceBytes: 3 << 20}})
}

func TestToolNamesMustBeUTF8(t *testing.T) {
	for _, tools := range [][]string{{"\xff"}, {"a\xff", "a\xfe"}} {
		if _, err := run(t, sandbox.Request{Source: `1`, Tools: tools}); err == nil {
			t.Fatalf("tools %q: want an error", tools)
		}
	}
}

func TestMaxMemoryBytesIsBounded(t *testing.T) {
	for _, n := range []uint64{512<<20 + 1, 4 << 30, 1 << 40} {
		if e, err := sandbox.NewEngine(context.Background(), sandbox.Options{MaxMemoryBytes: n}); err == nil {
			e.Close(context.Background())
			t.Fatalf("MaxMemoryBytes %d: want an error", n)
		}
	}
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{MaxMemoryBytes: 512 << 20})
	if err != nil {
		t.Fatal(err)
	}
	e.Close(context.Background())
}
