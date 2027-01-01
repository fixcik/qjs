package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"

	"github.com/fixcik/qjs/sandbox"
)

// Новый импорт в qjs.wasm (path_open, random_get, sock_*) — расширение
// поверхности, его надо добавлять осознанно.
func TestWasmImportsAreAllowlisted(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	cm, err := rt.CompileModule(ctx, sandbox.WasmBytes)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range cm.ImportedFunctions() {
		mod, name, _ := f.Import()
		got = append(got, mod+"."+name)
	}
	slices.Sort(got)
	want := []string{
		"sandbox.bytecode_loaded", "sandbox.call", "sandbox.interrupt", "sandbox.output", "sandbox.profile", "sandbox.take",
		"wasi_snapshot_preview1.clock_time_get", "wasi_snapshot_preview1.fd_close",
		"wasi_snapshot_preview1.fd_fdstat_get", "wasi_snapshot_preview1.fd_seek",
		"wasi_snapshot_preview1.fd_write",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("imports changed:\n got %v\nwant %v", got, want)
	}
}

// Сбой wasm-вызова (здесь — закрытие модуля по отмене контекста в режиме
// WithCloseOnContextDone) выбрасывает экземпляр; следующий запуск идёт на
// новом. Причина известна (контекст отменён), поэтому это исход срока, а не
// сбой движка.
func TestInstanceIsReplacedAfterFailure(t *testing.T) {
	e, err := sandbox.NewEngineCloseOnContextDone(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = e.Run(ctx, sandbox.Request{Source: `for (;;) {}`, Limits: sandbox.Limits{Timeout: time.Hour}})
	if se := wantKind(t, err, sandbox.KindTimeout); !errors.Is(se, context.DeadlineExceeded) {
		t.Fatalf("want the context cause, got %v", err)
	}
	res, err := e.Run(context.Background(), sandbox.Request{Source: `1 + 1`})
	if err != nil || string(res.Value) != "2" {
		t.Fatalf("next run: %s %v", res.Value, err)
	}
	if n := sandbox.InstancesCreated(e); n != 2 {
		t.Fatalf("want the failed instance replaced (2 created), got %d", n)
	}
}

func TestCaughtOutOfMemoryStillFailsTheRun(t *testing.T) {
	_, err := run(t, sandbox.Request{
		Source: `let a = []; try { for (;;) a.push(new Array(1e5).fill(1)) } catch (e) {} a = null; "ok"`,
		Limits: sandbox.Limits{Memory: 4 << 20},
	})
	wantKind(t, err, sandbox.KindMemory)
}

func TestLongHostErrorIsNotTruncated(t *testing.T) {
	msg := strings.Repeat("e", 1000)
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, &sandbox.ToolError{Message: msg}
	})
	res := mustOK(t, sandbox.Request{Source: `try { tools.x() } catch (e) { e.message.length }`, Tools: []string{"x"}, Host: host})
	if string(res.Value) != "1000" {
		t.Fatalf("message length %s, want 1000", res.Value)
	}
}

func TestPackageLevelRun(t *testing.T) {
	res, err := sandbox.Run(context.Background(), sandbox.Request{Source: `input * 2`, Input: json.RawMessage(`21`)})
	if err != nil || string(res.Value) != "42" {
		t.Fatalf("got %s %v", res.Value, err)
	}
}
