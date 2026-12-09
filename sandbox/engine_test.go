package sandbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

func TestParallelRunsDoNotInterfere(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*10+1)

	// Один зависший скрипт не мешает остальным.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := e.Run(context.Background(), sandbox.Request{Source: `while (true) {}`, Limits: sandbox.Limits{Timeout: 200 * time.Millisecond}})
		if se, ok := err.(*sandbox.Error); !ok || se.Kind != sandbox.KindTimeout {
			errs <- fmt.Errorf("looping script: want timeout, got %v", err)
		}
	}()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			host := sandbox.HostFunc(func(_ context.Context, _ string, args json.RawMessage) (json.RawMessage, error) {
				return args, nil
			})
			for i := 0; i < 10; i++ {
				res, err := e.Run(context.Background(), sandbox.Request{
					Source: `globalThis.mine = (globalThis.mine || 0) + 1;
						let s = 0; for (let k = 0; k < 20000; k++) s += k % 7;
						[input.w, input.i, tools.echo(input.w * 100 + input.i), mine, s]`,
					Input: json.RawMessage(fmt.Sprintf(`{"w":%d,"i":%d}`, w, i)),
					Tools: []string{"echo"},
					Host:  host,
				})
				if err != nil {
					errs <- err
					return
				}
				want := fmt.Sprintf(`[%d,%d,%d,1,59997]`, w, i, w*100+i)
				if string(res.Value) != want {
					errs <- fmt.Errorf("worker %d run %d: got %s, want %s", w, i, res.Value, want)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Много запусков подряд: рантайм освобождается целиком; экземпляр
// пересоздаётся только после исходов с пределом (память, срок), линейная
// память переиспользуемого экземпляра не растёт после прогрева.
func TestNoLeaksAcrossRuns(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())

	host := sandbox.HostFunc(func(_ context.Context, _ string, args json.RawMessage) (json.RawMessage, error) {
		return args, nil
	})
	// Короткий срок — только у сценариев, которые должны в него упереться:
	// остальные под нагрузкой не должны случайно закрывать экземпляр.
	const short, long = 20 * time.Millisecond, time.Minute
	scripts := []struct {
		src     string
		timeout time.Duration
	}{
		{`const a = []; for (let i = 0; i < 10000; i++) a.push({i, s: "v" + i}); tools.echo(a.length)`, long},
		{`throw new Error("x")`, long},
		{`let a = []; for (;;) a.push(new Array(1e4).fill(1))`, long},   // отказ по памяти
		{`function f() { return f() } f()`, long},                       // переполнение стека
		{`while (true) {}`, short},                                      // прерывание
		{`for (;;) JSON.stringify(new Array(1e5).fill({a: 1}))`, short}, // отказ аллокатора по сроку
		{`Promise.reject(1)`, long},
	}
	runAll := func() {
		for _, sc := range scripts {
			src := sc.src
			_, _ = e.Run(context.Background(), sandbox.Request{
				Source: src, Tools: []string{"echo"}, Host: host,
				Limits: sandbox.Limits{Memory: 4 << 20, Timeout: sc.timeout},
			})
			if leaked := sandbox.LastLeakedBytes(e); leaked != 0 {
				t.Fatalf("%q left %d bytes of the runtime allocated", src, leaked)
			}
		}
	}
	for i := 0; i < 5; i++ {
		runAll()
	}
	pagesAfterWarmup := sandbox.MemoryPages(e)
	for i := 0; i < 50; i++ {
		runAll()
	}
	if got := sandbox.MemoryPages(e); got != pagesAfterWarmup {
		t.Fatalf("linear memory grew from %d to %d pages", pagesAfterWarmup, got)
	}
	// Три сценария из семи упираются в предел и закрывают экземпляр.
	if n := sandbox.InstancesCreated(e); n != 1+3*55 {
		t.Fatalf("want %d instances, %d were created", 1+3*55, n)
	}
}
