package sandbox_test

import (
	"context"
	"encoding/json"
	"fmt"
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

// Память: базовый расход пустого экземпляра и пик на типичном скрипте.
// peak-B — пик рантайма QuickJS (то, что ограничивает Limits.Memory),
// wasm-B — линейная память экземпляра (то, что держит процесс).
func BenchmarkMemoryFootprint(b *testing.B) {
	ctx := context.Background()
	payload := json.RawMessage(`{"data":"` + strings.Repeat("x", 20<<10) + `"}`)
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return payload, nil
	})
	cases := []struct {
		name string
		req  sandbox.Request
	}{
		{"empty_eval", sandbox.Request{Source: ``}},
		{"bridge_20x20KB", sandbox.Request{
			Source: `const arg = {data: "y".repeat(20 * 1024)}; const out = [];
				for (let i = 0; i < 20; i++) out.push(tools.fetch(arg).data);
				out.reduce((n, s) => n + s.length, 0)`,
			Tools: []string{"fetch"},
			Host:  host,
		}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			e, err := sandbox.NewEngine(ctx, sandbox.Options{PoolSize: 1})
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close(ctx)
			fresh, err := sandbox.FreshInstancePages(ctx, e)
			if err != nil {
				b.Fatal(err)
			}
			var peak uint64
			for b.Loop() {
				res, err := e.Run(ctx, c.req)
				if err != nil {
					b.Fatal(err)
				}
				peak = res.Usage.PeakMemoryBytes
			}
			b.ReportMetric(float64(peak), "peak-B")
			b.ReportMetric(float64(fresh)*65536, "fresh-wasm-B")
			b.ReportMetric(float64(sandbox.MemoryPages(e))*65536, "wasm-B")
		})
	}
}

// Операции, в которые добавлены опросы срока: цена на обычных данных.
func BenchmarkPolledBuiltins(b *testing.B) {
	ctx := context.Background()
	for _, c := range []struct{ name, src string }{
		{"typical_script", `const xs = []; for (let i = 0; i < 2000; i++) xs.push({id: i, k: "key" + (i * 7919 % 2000)});
			xs.sort((a, b) => a.k < b.k ? -1 : a.k > b.k ? 1 : 0);
			const m = new Map(xs.map(x => [x.k, x])); let n = 0;
			for (const x of xs) n += m.get(x.k).id;
			const back = JSON.parse(JSON.stringify(xs.slice(0, 200)));
			back.map(x => x.k.replace(/(\w+?)(\d+)/, "$2-$1")).join().length + n`},
		{"indexOf_ints", `const a = Array.from({length: 1e5}, (_, i) => i); let n = 0; for (let i = 0; i < 100; i++) n += a.indexOf(-1) + a.includes(-1); n`},
		{"indexOf_strings", `const a = Array.from({length: 1e5}, (_, i) => "key" + (1e5 + i)); let n = 0; for (let i = 0; i < 50; i++) n += a.indexOf("key000000"); n`},
		{"sort_strings", `Array.from({length: 1e5}, (_, i) => "key" + i * 7919 % 100003).sort().length`},
		{"string_compare", `const a = "status:active", b = "status:closed"; let n = 0; for (let i = 0; i < 2e6; i++) { if (a === b) n++; if (a < b) n++ } n`},
		{"map_strings", `const m = new Map; for (let i = 0; i < 2e5; i++) m.set("key" + i % 5000, i); m.size`},
		{"inherited_methods", `class A { f() { return 1 } } class B extends A {} class C extends B {} class D extends C {}
			const o = new D; let n = 0; for (let i = 0; i < 2e6; i++) n += o.f(); n`},
		{"dynamic_keys", `const o = {}; for (let i = 0; i < 5e5; i++) o["key" + i % 1000] = i; Object.keys(o).length`},
		{"object_spread", `let o = {a: 1, b: 2, c: 3, d: 4}; for (let i = 0; i < 2e5; i++) o = {...o, a: i}; o.a`},
		{"number_parse", `let n = 0; for (let i = 0; i < 1e6; i++) n += +"12345.5"; n`},
		{"regexp", `const s = "id=123; name=alpha; ".repeat(2000); let n = 0; for (const m of s.matchAll(/(\w+)=(\w+)/g)) n += m[2].length; n`},
		{"regexp_steps", `const s = "lorem ipsum dolor ".repeat(2e4); let n = 0; for (let i = 0; i < 10; i++) n += /[a-z]+ \d|dolor sit/.test(s); n`},
		{"bigint_2048", `const a = (1n << 2048n) - 3n, b = (1n << 1024n) - 5n; let x = 0n; for (let i = 0; i < 2e4; i++) x = a * b / b % a; String(x).length`},
		{"compile", `const s = "function f(a, b) { let c = a + b; for (let i = 0; i < c; i++) { if (i % 2) c += i } return c }\n".repeat(3000); new Function(s); 1`},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if _, err := testEngine.Run(ctx, sandbox.Request{Source: c.src, Limits: sandbox.Limits{Timeout: time.Minute, Memory: 112 << 20}}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// benchScript — скрипт около 17 КиБ: 38 функций со своими регулярными
// выражениями, шаблонами и замыканиями; исполняется каждая, на коротком входе.
func benchScript() string {
	var b strings.Builder
	b.WriteString("const out = [];\n")
	for i := range 38 {
		fmt.Fprintf(&b, `// Разбор поля %[1]d.
function field%[1]d(text, opts = {}) {
  const head = /^\s*(?<key>[a-zа-я_]+%[1]d)\s*[:=]\s*(?<value>.+?)\s*$/iu;
  const m = head.exec(text);
  if (!m) return { key: null, error: `+"`field %[1]d: no match in ${text.length} chars`"+` };
  const parts = m.groups.value.split(/[,;]\s*/).map((p) => p.trim());
  return { key: m.groups.key, parts, wide: parts.some((p) => p.length > (opts.max ?? 80)) };
}
out.push(field%[1]d(input.text));
`, i)
	}
	b.WriteString("out.filter((r) => r.key).length\n")
	return b.String()
}

// Кэш байткода: off — без него, miss — первый запуск текста, hit — повторный.
func BenchmarkBytecodeCache(b *testing.B) {
	ctx := context.Background()
	src := benchScript()
	input := json.RawMessage(`{"text":"name7: alpha, beta; gamma"}`)
	for _, c := range []struct {
		name   string
		cache  int
		unique bool
	}{{"off", 0, false}, {"miss", 64 << 20, true}, {"hit", 64 << 20, false}} {
		b.Run(c.name, func(b *testing.B) {
			e := newTestEngine(b, sandbox.Options{BytecodeCacheBytes: c.cache})
			b.SetBytes(int64(len(src)))
			for i := 0; b.Loop(); i++ {
				s := src
				if c.unique {
					s = fmt.Sprintf("%s// %d", src, i)
				}
				res, err := e.Run(ctx, sandbox.Request{Source: s, Input: input, Limits: sandbox.Limits{Timeout: time.Minute}})
				if err != nil || string(res.Value) != "0" && string(res.Value) != "1" {
					b.Fatalf("%s %v", res.Value, err)
				}
			}
		})
	}
}
