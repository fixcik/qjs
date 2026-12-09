package sandbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

func TestAsFunction(t *testing.T) {
	res := mustOK(t, sandbox.Request{
		Source:     "const v = await Promise.resolve(input.x);\nif (v > 1) return v * 2;\nreturn 0",
		Input:      json.RawMessage(`{"x":21}`),
		AsFunction: true,
	})
	if string(res.Value) != "42" {
		t.Fatalf("want 42, got %s", res.Value)
	}
	// Без return результат — undefined, то есть null.
	res = mustOK(t, sandbox.Request{Source: `1 + 1`, AsFunction: true})
	if string(res.Value) != "null" {
		t.Fatalf("want null without return, got %s", res.Value)
	}
	// Номера строк не сдвигаются.
	_, err := run(t, sandbox.Request{Source: "const a = 1;\n\nthrow new Error('line three')", AsFunction: true})
	se := wantKind(t, err, sandbox.KindScript)
	if !strings.Contains(se.Stack, "<script>:3") {
		t.Fatalf("want line 3 in the stack, got %q", se.Stack)
	}
	_, err = run(t, sandbox.Request{Source: "const a = 1;\nlet = ;", AsFunction: true})
	se = wantKind(t, err, sandbox.KindSyntax)
	if !strings.Contains(se.Message+se.Stack, ":2") {
		t.Fatalf("want line 2 in the syntax error, got %q / %q", se.Message, se.Stack)
	}
	// Комментарий в последней строке не ломает обёртку.
	res = mustOK(t, sandbox.Request{Source: "return 7 // done", AsFunction: true})
	if string(res.Value) != "7" {
		t.Fatalf("want 7, got %s", res.Value)
	}
	// По умолчанию return на верхнем уровне — синтаксическая ошибка.
	_, err = run(t, sandbox.Request{Source: `return 1`})
	wantKind(t, err, sandbox.KindSyntax)
}

func TestNoLogKeepsNothing(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `console.log("x"); 1`, Limits: sandbox.Limits{MaxLogBytes: sandbox.NoLog}})
	if len(res.Logs) != 0 || !res.LogsTruncated {
		t.Fatalf("want no logs and the truncation flag, got %q %v", res.Logs, res.LogsTruncated)
	}
}

// Пустые строки лога расходуют предел: цикл console.log("") не раздувает
// кучу Go до срока.
func TestEmptyLogLinesAreBounded(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res, err := run(t, sandbox.Request{Source: `for (;;) console.log("")`, Limits: sandbox.Limits{Timeout: time.Second}})
	wantKind(t, err, sandbox.KindTimeout)
	runtime.ReadMemStats(&after)
	if !res.LogsTruncated || len(res.Logs) > sandbox.DefaultLimits.MaxLogBytes {
		t.Fatalf("want at most %d lines and the truncation flag, got %d, %v", sandbox.DefaultLimits.MaxLogBytes, len(res.Logs), res.LogsTruncated)
	}
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > 64<<20 {
		t.Fatalf("Go heap grew by %d bytes", grown)
	}
}

// По умолчанию (PoolSize 0) и при PoolSize < 0 каждый запуск идёт на свежем
// экземпляре.
func TestFreshInstancePerRun(t *testing.T) {
	for _, size := range []int{0, -1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) { testFreshInstancePerRun(t, size) })
	}
}

func testFreshInstancePerRun(t *testing.T, poolSize int) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: poolSize})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	// Первый запуск раздувает линейную память; второй начинается с чистой.
	if _, err := e.Run(context.Background(), sandbox.Request{Source: `const a = new Array(2e6).fill(1); 0`}); err != nil {
		t.Fatal(err)
	}
	fresh := sandbox.LastStartPages(e)
	if _, err := e.Run(context.Background(), sandbox.Request{Source: `0`}); err != nil {
		t.Fatal(err)
	}
	if got := sandbox.LastStartPages(e); got != fresh {
		t.Fatalf("second run started with %d pages, a fresh instance has %d", got, fresh)
	}
	if n := sandbox.InstancesCreated(e); n != 2 {
		t.Fatalf("want 2 instances for 2 runs, got %d", n)
	}
}

func TestNowOutOfRangeIsRejected(t *testing.T) {
	for _, now := range []time.Time{
		time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		_, err := run(t, sandbox.Request{Source: `Date.now()`, Now: now})
		var se *sandbox.Error
		if err == nil || errorsAs(err, &se) {
			t.Fatalf("%v: want a request error, got %v", now, err)
		}
	}
	res := mustOK(t, sandbox.Request{Source: `new Date().getUTCFullYear()`, Now: time.Date(2261, 6, 1, 0, 0, 0, 0, time.UTC)})
	if string(res.Value) != "2261" {
		t.Fatalf("want 2261, got %s", res.Value)
	}
}

// Срок, истёкший при получении текста исключения (toString или геттер
// stack уходят в цикл), — timeout, а не ошибка скрипта.
func TestDeadlineWhileReportingError(t *testing.T) {
	for _, src := range []string{
		`throw { toString() { for (;;) {} } }`,
		`const e = new Error("x"); Object.defineProperty(e, "stack", { get() { for (;;) {} } }); throw e`,
		`const e = new Error("x"); Object.defineProperty(e, "message", { get() { for (;;) {} } }); throw e`,
	} {
		t.Run(src[:20], func(t *testing.T) {
			err := runBounded(t, context.Background(), sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: 50 * time.Millisecond}}, 5*time.Second)
			wantKind(t, err, sandbox.KindTimeout)
		})
	}
}

// Опрос срока в аллокаторе включён: встроенная функция с выделениями
// спрашивает хост, не дожидаясь интерпретатора.
func TestAllocatorPollsDeadline(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	if _, err := e.Run(context.Background(), sandbox.Request{Source: `JSON.stringify(new Array(2e5).fill({a: 1})).length`}); err != nil {
		t.Fatal(err)
	}
	if sandbox.LastAllocPolls(e) == 0 {
		t.Fatal("the allocator never polled the deadline")
	}
}

// Рубеж «итог по флагу памяти»: скрипт перехватывает отказ и сразу
// возвращает значение, без вызовов, которые дошли бы до опроса прерываний.
func TestCaughtOutOfMemoryReturnedImmediately(t *testing.T) {
	_, err := run(t, sandbox.Request{
		Source: `let r = "ok"; try { "x".repeat(8 << 20) } catch (e) { r = "caught" } r`,
		Limits: sandbox.Limits{Memory: 4 << 20},
	})
	wantKind(t, err, sandbox.KindMemory)
}
