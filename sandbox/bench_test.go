package sandbox_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

func BenchmarkCompile(b *testing.B) {
	ctx := context.Background()
	for b.Loop() {
		e, err := sandbox.NewEngine(ctx, sandbox.Options{})
		if err != nil {
			b.Fatal(err)
		}
		_ = e.Close(ctx)
	}
}

func BenchmarkNewInstance(b *testing.B) {
	ctx := context.Background()
	for b.Loop() {
		if err := sandbox.NewInstanceAndClose(ctx, testEngine); err != nil {
			b.Fatal(err)
		}
	}
}

// Запуск на экземпляре из пула: новый JSRuntime и JSContext, разбор, исполнение.
func BenchmarkTrivialEval(b *testing.B) {
	ctx := context.Background()
	for b.Loop() {
		if _, err := testEngine.Run(ctx, sandbox.Request{Source: `1 + 1`}); err != nil {
			b.Fatal(err)
		}
	}
}

const loop5M = `let s = 0; for (let i = 0; i < 5e6; i++) { s += i % 7 } s`

func BenchmarkLoop5M(b *testing.B) {
	ctx := context.Background()
	closing, err := sandbox.NewEngineCloseOnContextDone(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer closing.Close(ctx)
	for _, c := range []struct {
		name string
		e    *sandbox.Engine
	}{
		{"interrupt_handler", testEngine},
		{"close_on_context_done", closing},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				res, err := c.e.Run(ctx, sandbox.Request{Source: loop5M, Limits: sandbox.Limits{Timeout: time.Minute}})
				if err != nil || string(res.Value) != "14999995" {
					b.Fatalf("%s %v", res.Value, err)
				}
			}
		})
	}
}

// Цикл из встроенных вызовов: цена платы тиками за вызов функции на C.
func BenchmarkNativeCalls5M(b *testing.B) {
	ctx := context.Background()
	for b.Loop() {
		res, err := testEngine.Run(ctx, sandbox.Request{
			Source: `let s = 0; for (let i = 0; i < 5e6; i++) { s += Math.abs(i % 7) } s`,
			Limits: sandbox.Limits{Timeout: time.Minute},
		})
		if err != nil || string(res.Value) != "14999995" {
			b.Fatalf("%s %v", res.Value, err)
		}
	}
}

// 20 вызовов моста, аргументы и ответ — около 20 КБ JSON каждый.
func BenchmarkBridge20x20KB(b *testing.B) {
	ctx := context.Background()
	payload := json.RawMessage(`{"data":"` + strings.Repeat("x", 20<<10) + `"}`)
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return payload, nil
	})
	req := sandbox.Request{
		Source: `const arg = {data: "y".repeat(20 * 1024)}; let n = 0;
			for (let i = 0; i < 20; i++) n += tools.fetch(arg).data.length;
			n`,
		Tools: []string{"fetch"},
		Host:  host,
	}
	var js, bridge time.Duration
	for b.Loop() {
		res, err := testEngine.Run(ctx, req)
		if err != nil || string(res.Value) != "409600" {
			b.Fatalf("%s %v", res.Value, err)
		}
		js += res.Usage.Duration - res.Usage.BridgeDuration
		bridge += res.Usage.BridgeDuration
	}
	// Срок (Limits.Timeout) списывается только с js-ns/op.
	b.ReportMetric(float64(js.Nanoseconds())/float64(b.N), "js-ns/op")
	b.ReportMetric(float64(bridge.Nanoseconds())/float64(b.N), "bridge-ns/op")
}
