package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// runBound — верхняя граница на возврат одного запуска в свипах: запуск,
// который за неё не вернулся, считаем зависшим. Свипы, где срок не
// проверяется, задают Timeout в минуту: восемь одновременных запусков при
// GOMAXPROCS=1 иначе упираются в срок по стене.
const runBound = 10 * time.Second

// sweep прогоняет n запусков в несколько потоков и проверяет каждый итог.
// Зависший запуск остаётся в горутине, тест падает.
func sweep(t *testing.T, e *sandbox.Engine, n int, req func(i int) sandbox.Request, check func(i int, res sandbox.Result, err error) error) {
	t.Helper()
	var next atomic.Int64
	var failures atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for failures.Load() < 5 {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				type outcome struct {
					res sandbox.Result
					err error
				}
				done := make(chan outcome, 1)
				r := req(i)
				go func() {
					res, err := e.Run(context.Background(), r)
					done <- outcome{res, err}
				}()
				select {
				case o := <-done:
					if err := check(i, o.res, o.err); err != nil {
						failures.Add(1)
						t.Errorf("run %d: %v", i, err)
					}
				case <-time.After(runBound):
					failures.Add(1)
					t.Errorf("run %d did not return within %v", i, runBound)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// okOr: успех со значением want либо *Error одного из видов, не по ловушке.
func okOr(res sandbox.Result, err error, want string, kinds ...sandbox.ErrorKind) error {
	if err == nil {
		if string(res.Value) != want {
			return fmt.Errorf("got %s, want %s", res.Value, want)
		}
		return nil
	}
	var se *sandbox.Error
	if !errors.As(err, &se) {
		return fmt.Errorf("engine failure: %v", err)
	}
	if se.Trapped {
		return fmt.Errorf("wasm trap classified as %s: %v", se.Kind, err)
	}
	for _, k := range kinds {
		if se.Kind == k {
			return nil
		}
	}
	return fmt.Errorf("unexpected outcome: %v", err)
}

func newEngine(t *testing.T, opts sandbox.Options) *sandbox.Engine {
	t.Helper()
	e, err := sandbox.NewEngine(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	return e
}

// Отказ памяти при построении контекста: QuickJS освобождал контекст, не
// сняв его со списка сборщика, и освобождение рантайма зацикливалось
// (пределы 12 648–13 152 и 28 072–28 096 байт), а отказы внутри
// JS_AddIntrinsic* не видны вовсе. Контекст строится без предела, предел
// сверяется после. Свип идёт ниже MinMemory, чтобы проверить сам C.
func TestTinyMemoryLimitsReturn(t *testing.T) {
	e := newEngine(t, sandbox.Options{})
	sandbox.DisableMemoryFloor(e)
	const from, to, step = 1 << 10, 160 << 10, 8
	sweep(t, e, (to-from)/step+1, func(i int) sandbox.Request {
		return sandbox.Request{Source: "1", Limits: sandbox.Limits{Memory: uint64(from + i*step), Timeout: time.Minute}}
	}, func(i int, res sandbox.Result, err error) error {
		return okOr(res, err, "1", sandbox.KindMemory)
	})
	// Предел меньше расхода построенного контекста — отказ сразу, скрипт не исполняется.
	res, err := e.Run(context.Background(), sandbox.Request{Source: "1", Limits: sandbox.Limits{Memory: 1 << 10}})
	if okOr(res, err, "", sandbox.KindMemory) != nil || err == nil {
		t.Fatalf("Memory 1 KiB: want memory, got %s %v", res.Value, err)
	}
	for _, m := range []uint64{12800, 28080} {
		sweep(t, e, 1, func(int) sandbox.Request {
			return sandbox.Request{Source: "1", Limits: sandbox.Limits{Memory: m, Timeout: time.Minute}}
		}, func(_ int, res sandbox.Result, err error) error {
			if err := okOr(res, err, "1", sandbox.KindMemory); err != nil {
				return fmt.Errorf("Memory %d: %w", m, err)
			}
			return nil
		})
	}
}

func TestMemoryAndStackFloors(t *testing.T) {
	for _, l := range []sandbox.Limits{
		{Memory: sandbox.MinMemory - 1},
		{StackBytes: sandbox.MinStackBytes - 1},
		{StackBytes: 1},
	} {
		_, err := run(t, sandbox.Request{Source: "1", Limits: l})
		var se *sandbox.Error
		if err == nil || errors.As(err, &se) {
			t.Fatalf("%+v: want a request error, got %v", l, err)
		}
	}
	mustOK(t, sandbox.Request{Source: "1", Limits: sandbox.Limits{Memory: sandbox.MinMemory}})
	_, err := run(t, sandbox.Request{Source: "function f() { return f() } f()", Limits: sandbox.Limits{StackBytes: sandbox.MinStackBytes}})
	se := wantKind(t, err, sandbox.KindStack)
	if !strings.HasPrefix(se.Message, "RangeError:") {
		t.Fatalf("overflow at the smallest stack is not a RangeError: %q", se.Message)
	}
}

// Срок, истекший на любом опросе (в том числе сразу после построения
// контекста), даёт успех или timeout, но не зависание и не сбой.
func TestInterruptAtEveryEarlyPoll(t *testing.T) {
	e := newEngine(t, sandbox.Options{})
	src := `const a = []; for (let i = 0; i < 3000; i++) a.push({i}); a.length`
	sweep(t, e, 400, func(i int) sandbox.Request {
		return sandbox.WithInterruptAt(sandbox.Request{Source: src}, uint64(i+1))
	}, func(i int, res sandbox.Result, err error) error {
		return okOr(res, err, "3000", sandbox.KindTimeout)
	})
}

// С CloseOnContextDone отмена в любой момент, включая создание экземпляра,
// — исход timeout, а не ошибка движка.
func TestCloseOnContextDoneCancelIsTimeout(t *testing.T) {
	e := newEngine(t, sandbox.Options{CloseOnContextDone: true})
	for i := 0; i < 300; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		go func(d time.Duration) {
			time.Sleep(d) // разные моменты отмены; от них зависит только, какой исход из двух
			cancel()
		}(time.Duration(i%30) * 20 * time.Microsecond)
		res, err := e.Run(ctx, sandbox.Request{Source: `let s = 0; for (let i = 0; i < 1e4; i++) s += i; s`})
		if err := okOr(res, err, "49995000", sandbox.KindTimeout); err != nil {
			t.Fatalf("cancel %d: %v", i, err)
		}
		cancel()
	}
}

// Принудительный срок в каждой точке компиляции большой функции: отказ
// выделения выходного буфера в resolve_variables и resolve_labels не должен
// давать ни ловушки, ни запуска усечённого байткода.
func TestInterruptDuringCompileHasNoTraps(t *testing.T) {
	e := newEngine(t, sandbox.Options{})
	body := strings.Repeat(`if(a){a++; b.push(()=>a)}else{a--; for(let i=0;i<2;i++){ try { b[i]=i } catch(e) { a=e } finally { a++ } }};`, 300)
	src := `var f = new Function("var a=0, b=[];" + ` + "`" + body + "`" + ` + "return a"); f()`
	res, err := e.Run(context.Background(), sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	want := string(res.Value)
	polls := int(sandbox.LastPolls(e))
	if polls < 50 {
		t.Fatalf("too few polls to sweep: %d", polls)
	}
	sweep(t, e, polls+50, func(i int) sandbox.Request {
		return sandbox.WithInterruptAt(sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Minute}}, uint64(i+1))
	}, func(i int, res sandbox.Result, err error) error {
		return okOr(res, err, want, sandbox.KindTimeout)
	})
}

// Усечённый байткод не должен исполняться: при отказе выделения буфера
// байткода посреди разбора итог — отказ по памяти, а не другое значение.
func TestTruncatedBytecodeNeverRuns(t *testing.T) {
	e := newEngine(t, sandbox.Options{})
	const n = 40000
	src := "let s = 0;\n" + strings.Repeat("s += 1;\n", n) + "s"
	want := fmt.Sprint(n)
	const from, to, step = 300 << 10, 2 << 20, 4099
	sweep(t, e, (to-from)/step+1, func(i int) sandbox.Request {
		return sandbox.Request{Source: src, Limits: sandbox.Limits{Memory: uint64(from + i*step), Timeout: time.Minute}}
	}, func(i int, res sandbox.Result, err error) error {
		return okOr(res, err, want, sandbox.KindMemory)
	})
}

// Отказ выделения буфера байткода посреди разбора: скрипт не должен
// исполниться даже частично. Вызов тула стоит первым, дальше код без
// выделений памяти: исход memory после вызова тула значит, что исполнялся
// усечённый байткод.
func TestTruncatedBytecodeDoesNotCallTools(t *testing.T) {
	e := newEngine(t, sandbox.Options{})
	const n = 40000
	src := "tools.x();\nlet s = 0;\n" + strings.Repeat("s += 1;\n", n) + "s"
	want := fmt.Sprint(n)
	const from, to, step = 300 << 10, 2 << 20, 4099
	called := make([]atomic.Bool, (to-from)/step+1)
	sweep(t, e, len(called), func(i int) sandbox.Request {
		return sandbox.Request{Source: src, Tools: []string{"x"}, Limits: sandbox.Limits{Memory: uint64(from + i*step), Timeout: time.Minute},
			Host: sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				called[i].Store(true)
				return json.RawMessage("null"), nil
			})}
	}, func(i int, res sandbox.Result, err error) error {
		if err != nil && called[i].Load() {
			return fmt.Errorf("the tool ran before the run failed: %v", err)
		}
		return okOr(res, err, want, sandbox.KindMemory)
	})
}

// Ошибки в глубокой рекурсии при нехватке памяти: build_backtrace растит
// буфер стека и при отказе бросает «out of memory», заменяя текущее
// исключение; объект ошибки при этом не должен освобождаться раньше времени.
func TestBacktraceUnderMemoryPressure(t *testing.T) {
	e := newEngine(t, sandbox.Options{})
	src := `function fooooooooooooooooooooooooooooooooooooooooooo(n) { if (n == 0) throw new Error("e"); return fooooooooooooooooooooooooooooooooooooooooooo(n - 1) }
let r = 0; for (let i = 0; i < 5; i++) { try { fooooooooooooooooooooooooooooooooooooooooooo(40) } catch (e) { r += e.stack.length } } r > 0`
	const from, to, step = sandbox.MinMemory, 400 << 10, 97
	sweep(t, e, (to-from)/step+1, func(i int) sandbox.Request {
		return sandbox.Request{Source: src, Limits: sandbox.Limits{Memory: uint64(from + i*step), Timeout: time.Minute}}
	}, func(i int, res sandbox.Result, err error) error {
		return okOr(res, err, "true", sandbox.KindMemory, sandbox.KindScript)
	})
	checkCanary(t, e)
}

func TestSourceLimitBoundary(t *testing.T) {
	const limit = 100
	src := strings.Repeat(" ", limit-1) + "1"
	mustOK(t, sandbox.Request{Source: src, Limits: sandbox.Limits{MaxSourceBytes: limit}})
	_, err := run(t, sandbox.Request{Source: src + " ", Limits: sandbox.Limits{MaxSourceBytes: limit}})
	wantKind(t, err, sandbox.KindSourceLimit)
}
