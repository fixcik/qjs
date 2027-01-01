package sandbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

const testCacheBytes = 8 << 20

func newTestEngine(t testing.TB, opts sandbox.Options) *sandbox.Engine {
	t.Helper()
	e, err := sandbox.NewEngine(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	return e
}

func echoHost() sandbox.Host {
	return sandbox.HostFunc(func(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		if name == "fail" {
			return nil, &sandbox.ToolError{Code: "bad", Message: "tool failed"}
		}
		return args, nil
	})
}

// outcome — всё, что хост видит от запуска, кроме времени и памяти.
type outcome struct {
	Value       string
	Logs        []string
	Kind        sandbox.ErrorKind
	Message     string
	Stack       string
	BridgeCalls int
}

func outcomeOf(t *testing.T, e *sandbox.Engine, r sandbox.Request) (outcome, sandbox.Usage) {
	t.Helper()
	res, err := e.Run(context.Background(), r)
	o := outcome{Value: string(res.Value), Logs: res.Logs, BridgeCalls: res.Usage.BridgeCalls}
	var se *sandbox.Error
	if errorsAs(err, &se) {
		if se.Trapped {
			t.Fatalf("the run trapped: %v", err)
		}
		o.Kind, o.Message, o.Stack = se.Kind, se.Message, se.Stack
	} else if err != nil {
		t.Fatalf("engine failure: %v", err)
	}
	return o, res.Usage
}

// cacheScripts — конструкции, у которых в байткоде своё представление:
// константы, имена, отладка, замыкания, виды функций.
var cacheScripts = map[string]string{
	"value":           `1 + 1`,
	"empty":           ``,
	"numbers":         `[0, -0, 1/-0, 2147483647, 2147483648, -2147483648, 1e308, 5e-324, 0.1, NaN].map(x => Object.is(x, -0) ? "-0" : String(x))`,
	"bigint":          `[0n, 1n, -1n, 127n, -128n, 255n, 4294967296n, -4294967296n, 123456789012345678901234567890n, -123456789012345678901234567890n].map(String)`,
	"strings":         `["", "ascii", "кириллица", "\u0000x", "\ud800", "😀", "a\u00ff", "\n"].map(s => [s.length, [...s].map(c => c.codePointAt(0))])`,
	"keys":            `const o = {1: "a", "2": "b", "4294967295": "c", "-1": "d", "кл": 1, z: 1, a: 2, __proto__: {p: 1}}; [Object.keys(o), o.p, JSON.stringify(o)]`,
	"regexp":          `[..."id=12; имя=Я; ID=7".matchAll(/(?<k>[a-zа-я]+)=(?<v>\d+|[А-Я])/giu)].map(m => [m.index, m.groups.k, m.groups.v]).concat([[/a.c/s.test("a\nc"), /(?<=\$)\d+/.exec("$42")[0], String(/[\/\\]/g), /\p{Lu}/v.flags]])`,
	"regexp_state":    `function f() { const r = /a/g; r.test("aa"); return r.lastIndex } [f(), f()]`,
	"template":        "function tag(s, ...v) { return [s, s.raw, v, Object.isFrozen(s), Object.isFrozen(s.raw), Object.getOwnPropertyDescriptor(s, 'length'), Object.getOwnPropertyDescriptor(s, 'raw').enumerable, Object.getOwnPropertyDescriptor(s, 0)] } const g = () => tag`a${1}\\u{41}${2}\\xg`; [g(), g()[0] === g()[0], `x${1 + 1}y`]",
	"classes":         `class A { #x = 1; static #n = 0; static s = "st"; get x() { return this.#x } set x(v) { this.#x = v } #m() { return ++A.#n } m() { return this.#m() } static { this.t = 5 } has(o) { return #x in o } } class B extends A { constructor() { super(); this.y = super.m() } ["comp" + 1]() { return new.target } } const b = new B; b.x += 4; [b.x, b.y, b.m(), A.s, A.t, b.has(b), b.has({}), B.name, b.comp1.name]`,
	"closures":        `let fs = []; for (let i = 0; i < 3; i++) fs.push(() => i++); const c = (() => { let n = 10; return {inc: () => ++n, get: () => n} })(); c.inc(); [fs.map(f => f() + f()), c.get(), typeof hoisted, hoisted(2)]; function hoisted(a, b = a * 2, ...r) { return [a, b, r.length, arguments.length] }`,
	"generators":      `function* g(n) { try { for (let i = 0; i < n; i++) { const x = yield i; if (x) console.log("got", x) } } finally { console.log("fin") } } const it = g(3); it.next(); it.next("a"); it.return(9); [...g(4)]`,
	"async":           `(async () => { const out = []; for await (const x of (async function* () { yield 1; yield Promise.resolve(2) })()) out.push(x); try { await Promise.reject(new Error("r")) } catch (e) { out.push(e.message) } return out })()`,
	"destructuring":   `const {a, b: {c = 5, ...rest} = {}, ...other} = {a: 1, b: {d: 2, e: 3}, f: 4}; const [x, , y = 7, ...z] = [1, 2, undefined, 4, 5]; [a, c, rest, other, x, y, z]`,
	"control":         `let r = []; outer: for (const i of [1, 2, 3]) { for (const k in {p: 1, q: 2}) { if (i === 2) continue outer; if (i === 3) break outer; r.push(k + i) } } switch (r.length) { case 1: r.push("one"); case 2: r.push("two"); default: r.push("def") } r`,
	"to_string":       "function  spaced ( a,b ) { /* c */ return a }\n[spaced.toString(), (x =>  x+1).toString(), class  Q { m( ) {} }.toString(), ({ get  z() { return 1 } }, spaced.length)]",
	"eval":            `var v = 1; const loc = 2; function f() { let inner = 3; return eval("inner + loc + v") } [f(), (0, eval)("typeof v"), new Function("a", "return a * 2")(21)]`,
	"strict":          `"use strict"; let e1; try { undeclared = 1 } catch (e) { e1 = e.name + ": " + e.message } [e1, (function () { return this === undefined })()]`,
	"sloppy":          `implicit = 1; var d = 5; [implicit, (function () { return this === globalThis })(), typeof globalThis.d, delete globalThis.d]`,
	"lexical_global":  `let a1 = 1; const b1 = 2; class C1 {} [typeof globalThis.a1, (0, eval)("a1 + b1"), typeof C1]`,
	"bridge":          `const r = tools.echo({q: input.q, n: [1, 2]}); let c; try { tools.fail() } catch (e) { c = [e.code, e.message] } console.log(r); [r, c]`,
	"clock_and_seed":  `[Date.now(), Math.random(), Math.random()]`,
	"iteration_order": `const m = {}; for (const k of ["b", "a", "10", "9"]) m[k] = k; [Object.keys(m), Reflect.ownKeys(function named(a) {})]`,
	"syntax_error":    "const a = 1;\nconst b = ;\n",
	"syntax_late":     "const a = 1;\nlet a = 2;\n",
	"syntax_regexp":   `/(/`,
	"syntax_strict":   `"use strict"; with ({}) {}`,
	"throw":           "function one() {\n  two(1);\n}\nfunction two(x) {\n\n  throw new TypeError('нет ' + x);\n}\none();",
	"throw_nested":    "const o = { m() { return [1].map(function cb() {\n   null.foo }) } };\n\no.m()",
	"throw_line":      "\n\n\n   undefinedName",
	"throw_value":     `throw {code: 5, toString() { return "custom" }}`,
	"reject":          `(async () => { await 1; throw new RangeError("async") })()`,
	"stack_property":  "function deep(n) { return n ? deep(n - 1) : new Error('x').stack }\ndeep(3)",
	"stack_overflow":  `function f() { return f() + 1 } f()`,
	"never_settles":   `new Promise(() => {})`,
	"out_of_memory":   `const a = []; for (;;) a.push(new Array(1e4).fill(1))`,
}

// Первый запуск (промах) и повторный (попадание) неотличимы от запуска без
// кэша: значение, лог, вид и текст ошибки, стек с номерами строк, вызовы моста.
func TestBytecodeCacheKeepsOutcomes(t *testing.T) {
	plain := newTestEngine(t, sandbox.Options{})
	for _, pool := range []int{0, 1} {
		cached := newTestEngine(t, sandbox.Options{PoolSize: pool, BytecodeCacheBytes: testCacheBytes})
		for name, src := range cacheScripts {
			for _, asFunction := range []bool{false, true} {
				t.Run(fmt.Sprintf("pool%d/%s/function=%v", pool, name, asFunction), func(t *testing.T) {
					r := sandbox.Request{
						Source: src, AsFunction: asFunction,
						Input: json.RawMessage(`{"q":"x","lexical":[1]}`), Tools: []string{"echo", "fail"}, Host: echoHost(),
						Now: time.UnixMilli(1700000000123), Seed: 7,
						Limits: sandbox.Limits{Memory: 8 << 20, Timeout: time.Minute},
					}
					want, wantUsage := outcomeOf(t, plain, r)
					for _, pass := range []string{"miss", "hit"} {
						got, usage := outcomeOf(t, cached, r)
						if !reflect.DeepEqual(got, want) {
							t.Fatalf("%s:\n got %+v\nwant %+v", pass, got, want)
						}
						if leaked := sandbox.LastLeakedBytes(cached); leaked != 0 {
							t.Fatalf("%s: %d bytes of the runtime leaked", pass, leaked)
						}
						if d := diff(usage.PeakMemoryBytes, wantUsage.PeakMemoryBytes); d > 4096 {
							t.Fatalf("%s: peak memory %d, want about %d", pass, usage.PeakMemoryBytes, wantUsage.PeakMemoryBytes)
						}
						if compiles := want.Kind != sandbox.KindSyntax; sandbox.LastFromBytecode(cached) != compiles {
							t.Fatalf("%s: script loaded from bytecode: %v, want %v", pass, !compiles, compiles)
						}
					}
				})
			}
		}
	}
}

func diff(a, b uint64) uint64 { return max(a, b) - min(a, b) }

func TestBytecodeCacheCompilesOnce(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	for i := range 5 {
		// Вход, зерно, часы и тулы на компиляцию не влияют.
		res, err := e.Run(context.Background(), sandbox.Request{
			Source: `input + 1`, Input: json.RawMessage(fmt.Sprint(i)), Seed: uint64(i),
			Now: time.Unix(int64(i), 0), Tools: []string{fmt.Sprintf("t%d", i)},
		})
		if err != nil || string(res.Value) != fmt.Sprint(i+1) {
			t.Fatalf("run %d: %s %v", i, res.Value, err)
		}
	}
	if _, _, compiled := sandbox.CacheStats(e); compiled != 1 {
		t.Fatalf("the script was compiled %d times, want 1", compiled)
	}
	// Одна компиляция — один лишний экземпляр.
	if n := sandbox.InstancesCreated(e); n != 6 {
		t.Fatalf("%d instances created, want 6", n)
	}
}

// Ключ различает тексты с одинаковым телом, но разной обёрткой.
func TestBytecodeCacheKeySeparatesSources(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	for range 2 {
		for _, c := range []struct {
			r    sandbox.Request
			want string
		}{
			{sandbox.Request{Source: `1; 2`}, "2"},
			{sandbox.Request{Source: `1; 2`, AsFunction: true}, "null"},
			{sandbox.Request{Source: `1; 3`}, "3"},
		} {
			res, err := e.Run(context.Background(), c.r)
			if err != nil || string(res.Value) != c.want {
				t.Fatalf("%q function=%v: got %s %v, want %s", c.r.Source, c.r.AsFunction, res.Value, err, c.want)
			}
		}
	}
}

// Байткод снимается на новом экземпляре, а не на простаивающем из пула, где
// уже исполнялся чужой скрипт, и этот экземпляр в пул не попадает.
func TestBytecodeIsCompiledOnCleanInstance(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{PoolSize: 2, BytecodeCacheBytes: testCacheBytes})
	hostile := sandbox.Request{Source: `Array.prototype.raw = "evil"; Object.prototype.x = 1;
		String.prototype.concat = () => "evil"; RegExp.prototype.exec = () => null; 1`}
	// Запуск внутри вызова моста: простаивают два экземпляра, и взятый из пула
	// для компиляции был бы заметен по их числу.
	outer := hostile
	outer.Source += "; tools.nested()"
	outer.Tools = []string{"nested"}
	outer.Host = sandbox.HostFunc(func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
		res, err := e.Run(ctx, hostile)
		return res.Value, err
	})
	if _, err := e.Run(context.Background(), outer); err != nil {
		t.Fatal(err)
	}
	if got := sandbox.IdleInstances(e); got != 2 {
		t.Fatalf("%d idle instances, want 2", got)
	}
	before := sandbox.InstancesCreated(e)
	victim := sandbox.Request{Source: "((s) => [s.raw.raw === undefined, /a(b)/.exec('ab')[1]])`q`"}
	res, err := e.Run(context.Background(), victim)
	if err != nil || string(res.Value) != `[true,"b"]` {
		t.Fatalf("got %s %v", res.Value, err)
	}
	if n := sandbox.InstancesCreated(e) - before; n != 1 {
		t.Fatalf("compiling created %d instances, want a new one", n)
	}
	if got := sandbox.IdleInstances(e); got != 2 {
		t.Fatalf("%d idle instances, want 2: compiling must neither take one nor add one", got)
	}

	// Байты те же, что у движка, где ничего не исполнялось.
	fresh := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	if _, err := fresh.Run(context.Background(), victim); err != nil {
		t.Fatal(err)
	}
	got, ok := sandbox.CachedBytecode(e, victim)
	want, wantOK := sandbox.CachedBytecode(fresh, victim)
	if !ok || !wantOK || len(want) == 0 || !bytes.Equal(got, want) {
		t.Fatalf("bytecode depends on earlier runs: %d and %d bytes", len(got), len(want))
	}
}

func TestBytecodeCacheIsBounded(t *testing.T) {
	const limit = 16 << 10
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: limit})
	script := func(i int) sandbox.Request {
		return sandbox.Request{Source: fmt.Sprintf(`const pad = %q; %d`, strings.Repeat("p", 1000), i)}
	}
	run := func(i int) {
		t.Helper()
		if res, err := e.Run(context.Background(), script(i)); err != nil || string(res.Value) != fmt.Sprint(i) {
			t.Fatalf("script %d: %s %v", i, res.Value, err)
		}
	}
	for i := range 40 {
		run(i)
		run(0) // держим первую запись свежей
		if _, used, _ := sandbox.CacheStats(e); used > limit {
			t.Fatalf("the cache holds %d bytes, limit %d", used, limit)
		}
	}
	if _, _, compiled := sandbox.CacheStats(e); compiled != 40 {
		t.Fatalf("%d compilations of 40 scripts: the recently used entry was evicted", compiled)
	}
	if _, ok := sandbox.CachedBytecode(e, script(1)); ok {
		t.Fatal("the oldest entry was not evicted")
	}
	entries, _, _ := sandbox.CacheStats(e)
	if entries < 2 {
		t.Fatalf("%d entries left, want several", entries)
	}
}

// Байткод, который не поместится в кэш или в экземпляр запуска, снимается один
// раз: запись остаётся пустой, а запуски идут по тексту.
func TestOversizedBytecodeIsCompiledOnce(t *testing.T) {
	for _, c := range []struct {
		name       string
		cacheBytes int
		sourceSize int
	}{
		{"larger than the cache", 16 << 10, 16 << 10},
		{"larger than the room in an instance", 64 << 20, 9 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: c.cacheBytes})
			r := sandbox.Request{
				Source: fmt.Sprintf(`%q.length`, strings.Repeat("x", c.sourceSize)),
				Limits: sandbox.Limits{MaxSourceBytes: 16 << 20, Timeout: time.Minute},
			}
			for range 3 {
				res, err := e.Run(context.Background(), r)
				if err != nil || string(res.Value) != fmt.Sprint(c.sourceSize) {
					t.Fatalf("got %s %v", res.Value, err)
				}
				if sandbox.LastFromBytecode(e) {
					t.Fatal("an oversized bytecode was used")
				}
			}
			entries, used, compiled := sandbox.CacheStats(e)
			if entries != 1 || used > 1<<10 || compiled != 1 {
				t.Fatalf("%d entries, %d bytes, %d compilations, want one empty entry and one compilation", entries, used, compiled)
			}
		})
	}
}

// Отказ компиляции запоминается, чтобы не компилировать текст дважды на
// каждом запуске; срок и отмена — нет.
func TestBytecodeCacheRemembersCompileFailures(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	for range 3 {
		_, err := e.Run(context.Background(), sandbox.Request{Source: `let = ;`})
		wantKind(t, err, sandbox.KindSyntax)
	}
	if entries, _, compiled := sandbox.CacheStats(e); entries != 1 || compiled != 1 {
		t.Fatalf("%d entries, %d compilations, want 1 and 1", entries, compiled)
	}
}

func TestInterruptedCompilationIsNotCached(t *testing.T) {
	for _, closing := range []bool{false, true} {
		e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes, CloseOnContextDone: closing})
		r := sandbox.Request{Source: strings.Repeat("var a = [1, 2, 3].map(x => x + 1);\n", 2000) + "a.length",
			Limits: sandbox.Limits{Timeout: time.Minute}}
		_, err := e.Run(context.Background(), sandbox.WithInterruptAt(r, 1))
		wantKind(t, err, sandbox.KindTimeout)
		if entries, _, _ := sandbox.CacheStats(e); entries != 0 {
			t.Fatal("an interrupted compilation was cached")
		}
		short := r
		short.Limits.Timeout = time.Nanosecond
		_, err = e.Run(context.Background(), short)
		if se := wantKind(t, err, sandbox.KindTimeout); !errorsIs(se, sandbox.ErrScriptTimeout) {
			t.Fatalf("want the script timeout, got %v", err)
		}
		if entries, _, _ := sandbox.CacheStats(e); entries != 0 {
			t.Fatal("a timed out compilation was cached")
		}
		res, err := e.Run(context.Background(), r)
		if err != nil || string(res.Value) != "3" {
			t.Fatalf("got %s %v", res.Value, err)
		}
		if code, _ := sandbox.CachedBytecode(e, r); len(code) == 0 {
			t.Fatal("the finished compilation was not cached")
		}
	}
}

// Прерывание на каждом опросе запуска из байткода: исход — срок, рантайм
// освобождён, следующий запуск верен.
func TestInterruptedRunFromBytecode(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{PoolSize: 1, BytecodeCacheBytes: testCacheBytes})
	var src strings.Builder
	for i := range 400 {
		fmt.Fprintf(&src, "function f%d(a) { const r = /x%d(\\d+)/g; return [a, 'k%d', r.source].map(v => `${v}`) }\n", i, i, i)
	}
	src.WriteString("f399(1).length")
	r := sandbox.Request{Source: src.String(), Limits: sandbox.Limits{Timeout: time.Minute}}
	for range 2 {
		if _, err := e.Run(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	polls := sandbox.LastPolls(e)
	if polls < 5 {
		t.Fatalf("only %d polls: the load is not interrupted", polls)
	}
	for n := uint64(1); n <= polls; n++ {
		_, err := e.Run(context.Background(), sandbox.WithInterruptAt(r, n))
		wantKind(t, err, sandbox.KindTimeout)
		if leaked := sandbox.LastLeakedBytes(e); leaked != 0 {
			t.Fatalf("interrupt at poll %d leaked %d bytes", n, leaked)
		}
	}
	if res, err := e.Run(context.Background(), r); err != nil || string(res.Value) != "3" {
		t.Fatalf("got %s %v", res.Value, err)
	}
}

// Предел памяти: на любом пределе исход с кэшем тот же, что без него.
func TestBytecodeCacheKeepsMemoryLimit(t *testing.T) {
	plain := newTestEngine(t, sandbox.Options{})
	cached := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	var src strings.Builder
	for i := range 300 {
		fmt.Fprintf(&src, "function f%d(a, b) { const c = a + b * %d; return c > 1 ? 'big%d' : /s%d/.test(c) }\n", i, i, i, i)
	}
	src.WriteString("f1(1, 2)")
	sweep := func(name string, requests []sandbox.Request) {
		t.Helper()
		fromCode := 0
		outcomes := map[sandbox.ErrorKind]int{}
		for i, r := range requests {
			r.Source, r.Limits.Timeout = src.String(), time.Minute
			want, wantUsage := outcomeOf(t, plain, r)
			outcomes[want.Kind]++
			for range 2 {
				got, usage := outcomeOf(t, cached, r)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s, request %d: got %+v, want %+v", name, i, got, want)
				}
				if want.Kind == "" && diff(usage.PeakMemoryBytes, wantUsage.PeakMemoryBytes) > 4096 {
					t.Fatalf("%s, request %d: peak memory %d, want about %d", name, i, usage.PeakMemoryBytes, wantUsage.PeakMemoryBytes)
				}
			}
			if sandbox.LastFromBytecode(cached) {
				fromCode++
			}
		}
		if outcomes[""] == 0 || outcomes[sandbox.KindMemory] == 0 || fromCode == 0 {
			t.Fatalf("%s misses a case: outcomes %v, %d runs from bytecode", name, outcomes, fromCode)
		}
	}
	var limits, inputs []sandbox.Request
	for limit := uint64(sandbox.MinMemory); limit <= 1536<<10; limit += 16 << 10 {
		limits = append(limits, sandbox.Request{Limits: sandbox.Limits{Memory: limit}})
	}
	// Байткод снят без input, а память под компиляцию в запуске делит с ним:
	// на этих размерах компиляция перестаёт помещаться, а загрузка ещё нет.
	inputs = append(inputs, sandbox.Request{Limits: sandbox.Limits{Memory: 1 << 20}})
	for n := 640 << 10; n <= 780<<10; n += 4 << 10 {
		inputs = append(inputs, sandbox.Request{
			Input:  json.RawMessage(`"` + strings.Repeat("i", n) + `"`),
			Limits: sandbox.Limits{Memory: 1 << 20},
		})
	}
	sweep("memory limits", limits)
	sweep("input sizes", inputs)
}

// Предел стека при компиляции: вложенность у самой границы.
func TestBytecodeCacheKeepsCompileStackLimit(t *testing.T) {
	plain := newTestEngine(t, sandbox.Options{})
	cached := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	for _, c := range []struct {
		name, open, body, close string
	}{
		{"parens", "(", "1", ")"},
		{"functions", "(() => ", "1", ")()"},
	} {
		t.Run(c.name, func(t *testing.T) {
			outcomes := map[sandbox.ErrorKind]int{}
			for depth := 4; depth <= 400; depth += 4 {
				r := sandbox.Request{
					Source: strings.Repeat(c.open, depth) + c.body + strings.Repeat(c.close, depth),
					Limits: sandbox.Limits{StackBytes: sandbox.MinStackBytes, Timeout: time.Minute},
				}
				want, _ := outcomeOf(t, plain, r)
				outcomes[want.Kind]++
				for range 2 {
					if got, _ := outcomeOf(t, cached, r); !reflect.DeepEqual(got, want) {
						t.Fatalf("depth %d: got %+v, want %+v", depth, got, want)
					}
				}
			}
			if len(outcomes) < 2 {
				t.Fatalf("the sweep does not cross the limit: %v", outcomes)
			}
		})
	}
}

// Время первой компиляции расходует Limits.Timeout, как без кэша.
func TestFirstCompilationCountsAgainstTimeout(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	// Тела функций компилируются, но не исполняются: опросы идут от компиляции.
	r := sandbox.Request{Source: "function f() {" + strings.Repeat("g([1, 2, 3], x => x + 1);\n", 5000) + "} 1",
		Limits: sandbox.Limits{Timeout: time.Minute}}
	if _, err := e.Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	miss := sandbox.LastPolls(e)
	if _, err := e.Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if hit := sandbox.LastPolls(e); miss < 2*hit {
		t.Fatalf("polls: %d on a miss, %d on a hit; compilation is not accounted", miss, hit)
	}
}

func TestBytecodeCacheParallelRuns(t *testing.T) {
	// Кэш вмещает лишь часть скриптов: чтение, запись и вытеснение идут разом.
	e := newTestEngine(t, sandbox.Options{PoolSize: 2, BytecodeCacheBytes: 8 << 10})
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 30 {
				n := (w + i) % 12
				res, err := e.Run(context.Background(), sandbox.Request{
					Source: fmt.Sprintf("const pad = %q; input.w * 1000 + %d", strings.Repeat("p", 600), n),
					Input:  json.RawMessage(fmt.Sprintf(`{"w":%d}`, w)),
					Limits: sandbox.Limits{Timeout: time.Minute},
				})
				if want := fmt.Sprint(w*1000 + n); err != nil || string(res.Value) != want {
					t.Errorf("worker %d: got %s %v, want %s", w, res.Value, err, want)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// Память экземпляра кончается посреди записи байткода: усечённый поток в кэш
// не попадает, запуск идёт по тексту и даёт тот же исход.
func TestSerializationOutOfMemory(t *testing.T) {
	opts := sandbox.Options{MaxMemoryBytes: 32 << 20}
	plain := newTestEngine(t, opts)
	opts.BytecodeCacheBytes = 64 << 20
	cached := newTestEngine(t, opts)
	refused := 0
	for kib := 100; kib <= 1000; kib += 50 {
		// Каждая из вложенных функций хранит копию своего текста.
		r := sandbox.Request{
			Source: strings.Repeat("(() => ", 12) + `"` + strings.Repeat("s", kib<<10) + `".length` + strings.Repeat(")()", 12),
			Limits: sandbox.Limits{Memory: 16 << 20, Timeout: time.Minute, MaxSourceBytes: 2 << 20},
		}
		want, _ := outcomeOf(t, plain, r)
		for range 2 {
			if got, _ := outcomeOf(t, cached, r); !reflect.DeepEqual(got, want) {
				t.Fatalf("%d KiB: got %+v, want %+v", kib, got, want)
			}
		}
		if code, ok := sandbox.CachedBytecode(cached, r); ok && len(code) == 0 && want.Kind == "" && sandbox.SerializationFails(cached, r) {
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("serialization never ran out of memory")
	}
}

// Байткоду отведена своя память экземпляра: большому input и куче под самый
// предел движка достаётся не меньше, чем без кэша.
func TestBytecodeLeavesRoomForInput(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	for _, n := range []int{1 << 10, 9 << 20, 1 << 10} {
		input := json.RawMessage(`"` + strings.Repeat("i", n) + `"`)
		res, err := e.Run(context.Background(), sandbox.Request{Source: `input.length`, Input: input, Limits: sandbox.Limits{Timeout: time.Minute}})
		if err != nil || string(res.Value) != fmt.Sprint(n) {
			t.Fatalf("input of %d bytes: %s %v", n, res.Value, err)
		}
		if !sandbox.LastFromBytecode(e) {
			t.Fatalf("input of %d bytes: want a run from bytecode", n)
		}
	}
}

func TestBytecodeLeavesRoomForHeapAtEngineLimit(t *testing.T) {
	r := sandbox.Request{
		Source: "0&&(()=>{" + strings.Repeat("(a=>a);", 120000) + "});const a=[];for(let i=0;i<input;i++)a.push({i});a.length",
		Input:  json.RawMessage(`950000`),
		Limits: sandbox.Limits{Memory: 112 << 20, Timeout: time.Minute},
	}
	want, _ := outcomeOf(t, newTestEngine(t, sandbox.Options{}), r)
	if want.Value != "950000" {
		t.Fatalf("without the cache: %+v", want)
	}
	cached := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: 32 << 20})
	for _, pass := range []string{"miss", "hit"} {
		if got, _ := outcomeOf(t, cached, r); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %+v, want %+v", pass, got, want)
		}
		if !sandbox.LastFromBytecode(cached) {
			t.Fatalf("%s: want a run from bytecode", pass)
		}
	}
}

// У предельного движка места под байткод нет: кэш выключен, запуски идут.
func TestBytecodeCacheIsOffAtMaxEngineMemory(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{MaxMemoryBytes: sandbox.MaxEngineMemory, BytecodeCacheBytes: testCacheBytes})
	if res, err := e.Run(context.Background(), sandbox.Request{Source: `1 + 1`}); err != nil || string(res.Value) != "2" {
		t.Fatalf("got %s %v", res.Value, err)
	}
	if sandbox.LastFromBytecode(e) {
		t.Fatal("bytecode took memory above MaxEngineMemory")
	}
}

// У предела памяти запуск компилирует текст сам: компиляция для кэша с него не
// списывается, иначе срок расходовался бы дважды.
func TestTextRunDoesNotPayForCacheCompilation(t *testing.T) {
	plain := newTestEngine(t, sandbox.Options{})
	cached := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: 32 << 20})
	r := sandbox.Request{
		Source: "0&&(x=>{" + strings.Repeat("x`a`;", 100000) + "});1",
		Limits: sandbox.Limits{Timeout: time.Minute},
	}
	_, usage := outcomeOf(t, plain, r)
	r.Limits.Memory = usage.PeakMemoryBytes + 2<<20
	want, _ := outcomeOf(t, plain, r)
	polls := sandbox.LastPolls(plain)
	for _, pass := range []string{"miss", "hit"} {
		if got, _ := outcomeOf(t, cached, r); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %+v, want %+v", pass, got, want)
		}
		if sandbox.LastFromBytecode(cached) {
			t.Fatalf("%s: want a run from the source", pass)
		}
		if got := sandbox.LastPolls(cached); got > polls {
			t.Errorf("%s: %d polls, want at most %d as without the cache", pass, got, polls)
		}
	}
	if code, _ := sandbox.CachedBytecode(cached, r); len(code) == 0 {
		t.Fatal("no bytecode was offered to the run")
	}
}

// Срок, который компиляция и подготовка запуска исчерпали вместе, замечается и
// у скрипта без своих опросов.
func TestChargedCompilationStopsTheRun(t *testing.T) {
	r := sandbox.Request{
		Source: "0&&(()=>{" + strings.Repeat("(a=>a);", 5000) + "});1",
		Input:  json.RawMessage("[" + strings.Repeat("{},", 20000) + "{}]"),
		Limits: sandbox.Limits{Timeout: time.Minute},
	}
	probe := func(r sandbox.Request) uint64 {
		e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
		if _, err := e.Run(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		return sandbox.LastPolls(e)
	}
	total := probe(r)
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	_, err := e.Run(context.Background(), sandbox.WithInterruptAt(r, total))
	wantKind(t, err, sandbox.KindTimeout)
	if code, _ := sandbox.CachedBytecode(e, r); len(code) == 0 {
		t.Fatal("the compilation itself was interrupted")
	}
}
