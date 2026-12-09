package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fixcik/qjs/sandbox"
)

// После обрыва Host.Call больше не вызывается, даже если скрипт как-то
// продолжил исполнение.
func TestNoHostCallsAfterAbort(t *testing.T) {
	var calls int
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		calls++
		return nil, errors.New("stop")
	})
	_, err := run(t, sandbox.Request{
		Source: `try { tools.x() } catch (e) {} try { tools.x() } catch (e) {} tools.x()`,
		Tools:  []string{"x"},
		Host:   host,
	})
	wantKind(t, err, sandbox.KindHostAbort)
	if calls != 1 {
		t.Fatalf("want exactly one Host.Call, got %d", calls)
	}
}

func TestHostPanicIsAbort(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())

	boom := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		panic("host bug")
	})
	_, err = e.Run(context.Background(), sandbox.Request{Source: `try { tools.x() } catch (e) {} 1`, Tools: []string{"x"}, Host: boom})
	se := wantKind(t, err, sandbox.KindHostAbort)
	var hp *sandbox.HostPanicError
	if !errors.As(err, &hp) || hp.Value != "host bug" || len(hp.Stack) == 0 {
		t.Fatalf("want *HostPanicError with the value and a stack, got %v", err)
	}
	if strings.Contains(se.Message, "goroutine") || strings.Contains(se.Message, ".go:") {
		t.Fatalf("Go stack leaked into the message: %q", se.Message)
	}
	res, err := e.Run(context.Background(), sandbox.Request{Source: `1 + 1`})
	if err != nil || string(res.Value) != "2" {
		t.Fatalf("next run: %s %v", res.Value, err)
	}
	// Обрыв — исход с пределом: экземпляр закрывается.
	if n := sandbox.InstancesCreated(e); n != 2 {
		t.Fatalf("the instance must be replaced after a host abort, %d were created", n)
	}
}

func TestNilHostErrorsAreAborts(t *testing.T) {
	var nilTool *sandbox.ToolError
	for name, hostErr := range map[string]error{
		"Abort(nil)":        sandbox.Abort(nil),
		"typed nil":         nilTool,
		"wrapped typed nil": errorsJoin(nilTool),
	} {
		t.Run(name, func(t *testing.T) {
			host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				return nil, hostErr
			})
			_, err := run(t, sandbox.Request{Source: `try { tools.x() } catch (e) {} 1`, Tools: []string{"x"}, Host: host})
			wantKind(t, err, sandbox.KindHostAbort)
			mustOK(t, sandbox.Request{Source: `1`})
		})
	}
}

func errorsJoin(err error) error { return errors.Join(errors.New("context"), err) }
