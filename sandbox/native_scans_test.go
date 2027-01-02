package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// nativeScans — операции, где цена одного шага встроенного цикла или одной
// инструкции растёт с данными: сравнение и хеш длинных строк, цепочки
// прототипов, линейный поиск внутри цикла. Счётчик прерываний, считающий
// шаги, а не их цену, опрашивал срок раз в десятки секунд.
//
// setup строит данные, op идёт после отметки, от которой отсчитывается
// отмена. Без правки каждая op возвращалась позже чем через 5 с, большинство —
// позже чем через 20 с.
type nativeScan struct{ name, setup, op string }

var nativeScans = []nativeScan{
	// Сравнение длинных строк с общим началом.
	{"indexOf", longStrings, `Array(1e6).fill(p).indexOf(q)`},
	{"includes", longStrings, `Array(1e6).fill(p).includes(q)`},
	{"lastIndexOf", longStrings, `Array(1e6).fill(p).lastIndexOf(q)`},
	{"indexOf sparse", longStrings + `const a = Array(1e6).fill(p); a[2e6] = 1;`, `a.indexOf(q)`},
	{"indexOf BigInt", `const p = (1n << 200000n) + 1n, q = 1n << 200000n;`, `for (;;) Array(1e6).fill(p).indexOf(q)`},
	{"sort", longStrings + mixed, `a.sort()`},
	{"toSorted", longStrings + mixed, `a.toSorted()`},
	{"sort with comparator", longStrings + mixed, `a.sort((x, y) => x < y ? -1 : x > y ? 1 : 0)`},
	{"===", longStrings, `for (;;) p === q`},
	{"!=", longStrings, `for (;;) p != q`},
	{"<", longStrings, `for (;;) p < q`},
	{"switch", longStrings, `for (;;) switch (p) { case q: break }`},
	{"JSON.stringify replacer", longStrings, `JSON.stringify({}, [p].concat(Array(2e5).fill(q)))`},

	// Разбор числа из длинной строки.
	{"unary plus", longNumber, `for (;;) +n`},
	{"string == number", longNumber, `for (;;) n == 1`},
	{"string == BigInt", longNumber, `for (;;) n == 1n`},
	{"Math.max", longNumber, `Math.max(...Array(6e4).fill(n))`},
	{"Math.hypot", longNumber, `Math.hypot(...Array(6e4).fill(n))`},
	{"String.fromCharCode", longNumber, `String.fromCharCode(...Array(6e4).fill(n))`},
	{"Float64Array.of", longNumber, `Float64Array.of(...Array(6e4).fill(n))`},
	{"new Float64Array", longNumber, `new Float64Array(Array(1e6).fill(n))`},

	// Хеш длинных ключей.
	{"Map.groupBy", longStrings, `Map.groupBy(Array(1e6).fill(1), () => p)`},
	{"isSupersetOf", longStrings, `new Set([p]).isSupersetOf({size: 0, has() {}, keys: () => Array(1e6).fill(p).values()})`},
	{"Set.union", longStrings, `new Set([1]).union({size: 1, has() {}, keys: () => Array(1e6).fill(p).values()})`},

	// Цепочка прототипов.
	{"prototype get", deepPrototype, `for (;;) o.x`},
	{"prototype in", deepPrototype, `for (;;) "x" in o`},
	{"prototype set", deepPrototype + `const c = Object.create(o);`, `for (;;) { c.x = 1; delete c.x }`},
	{"indexOf over prototypes", deepPrototype + `o.length = 1e9;`, `Array.prototype.indexOf.call(o, 1)`},
	{"join over prototypes", deepPrototype + `o.length = 1e9;`, `Array.prototype.join.call(o, "")`},

	// Освобождение: запись убиралась из списка слабых ссылок ключа проходом
	// по нему, а оно не опрашивает срок вовсе.
	{"free of WeakMaps with a common key", `const k = {}; let a = []; for (let i = 0; i < 1e5; i++) { const w = new WeakMap; w.set(k, 1); a.push(w) } a.reverse();`, `a = null; for (;;);`},

	// Линейный поиск внутри встроенного цикла.
	{"proxy ownKeys", `const k = []; for (let i = 0; i < 2e5; i++) k.push("k" + i);`, `Reflect.ownKeys(new Proxy({}, {ownKeys: () => k}))`},
	{"replace with $<", `const t = "$<".repeat(3e6);`, `"a".replace(/(?<x>a)/, t)`},
	{"normalize marks", `const s = "\u0301\u0316".repeat(1.5e6);`, `s.normalize("NFD")`},
	{"localeCompare marks", `const s = "\u0301\u0316".repeat(1e6);`, `s.localeCompare("a")`},
	{"regexp literal", `const r = new RegExp("a".repeat(1e6) + "b"), s = "a".repeat(5e6);`, `r.test(s)`},
	{"regexp class of ranges", `let c = ""; for (let i = 0; i < 300; i++) c += String.fromCharCode(256 + i * 3) + "-" + String.fromCharCode(257 + i * 3); const s = "[" + c + "a".repeat(1.2e7) + "]";`, `new RegExp(s)`},
	{"regexp replace", missingInLong, `for (;;) s.replace(/[xy]z/g, "")`},
	{"regexp replace without a match", missingInLong, `for (;;) s.replace(/x/, "b")`},
	{"regexp split", missingInLong, `for (;;) s.split(/[xy]z/)`},
	{"regexp split by every character", missingInLong, `for (;;) s.split(/a/, 4e6).length = 0`},
	{"regexp match", missingInLong, `for (;;) s.match(/[xy]z/g)`},
	{"regexp greedy repeat", missingInLong, `for (;;) /^a+b$/.test(s)`},
	{"regexp quadratic repeat", missingInLong, `/a+b/.test(s)`},
	{"normalize of a normalized string", `const s = "я".repeat(2e7);`, `for (;;) s.normalize()`},
	{"throw in a long function", `const f = new Function("a", "if (a) {" + "a.b;\n".repeat(150000) + "} for (;;) try { null.x } catch {}");`, `f(0)`},

	// Код без циклов и вызовов: дорогую операцию прервать некому, пока счётчик
	// не сверит следующая инструкция.
	straight("straight-line get", deepPrototype, `o.z;`, `o`),
	straight("straight-line get of length", deepPrototype, `o.length;`, `o`),
	straight("straight-line set", deepPrototype+`Object.freeze(o);`, `o.z = 1;`, `o`),
	{"straight-line super get", deepPrototype + `const c = {m() { eval("super.z;".repeat(2e5)) }}; Object.setPrototypeOf(c, o);`, `c.m()`},
	straight("straight-line typeof", deepPrototype+`Object.setPrototypeOf(globalThis, o);`, `typeof z;`, ``),
	straight("straight-line with", deepPrototype, `with (o) z;`, `o`, `"var z;"`),
	straight("straight-line get of colliding keys", collidingLength, strings.Repeat(`o.length;`, 60), `o`),
	straight("straight-line ==", longStrings+`const r = s + "b";`, `p == r;`, `p, r`),
	straight("straight-line !==", longStrings+`const r = s + "b";`, `p !== r;`, `p, r`),
	straight("straight-line <", longStrings+`const r = s + "b";`, `p < r;`, `p, r`),
	straight("straight-line == of BigInt", bigInts, strings.Repeat(`x == y;`, 60), `x, y`),
	straight("straight-line < of BigInt", bigInts, strings.Repeat(`x < y;`, 60), `x, y`),
	straight("straight-line < of BigInt and a fraction", bigInts, strings.Repeat(`x < 1.5;`, 60), `x`),
	straight("straight-line unary plus", longNumber, `+n;`, `n`),
	straight("straight-line minus", longNumber, `n - 1;`, `n`),
	straight("straight-line and", longNumber, `n & 1;`, `n`),
	straight("straight-line increment", longNumber, `x = n; x++;`, `n`, `"let x;"`),
	straight("straight-line array length", `const a = []; for (let i = 0; i < 1e5; i++) a["k" + i] = 1; a[1e6] = 1;`, `a.length = 1e5; a.length = 0;`, `a`),
	straight("straight-line throw", ``, `try { c = 1 } catch {}`, ``, `"const c = 0; if (c) {" + "c.b;\n".repeat(5e5) + "}"`),
}

// straight — op 1e4 раз подряд (больше блоков try в одну функцию не помещается)
// в теле функции с параметрами params; параметры берут одноимённые переменные
// скрипта. Компиляция остаётся в подготовке: она опрашивает срок сама.
func straight(name, setup, op, params string, prologue ...string) nativeScan {
	start := `""`
	if len(prologue) > 0 {
		start = prologue[0]
	}
	return nativeScan{
		name:  name,
		setup: setup + fmt.Sprintf("const f = new Function(%q, %s + %q.repeat(1e4));", params, start, op),
		op:    "f(" + params + ")",
	}
}

const (
	longStrings     = `const s = "a".repeat(2e7), p = s + "b", q = s + "c";`
	mixed           = `const v = [p, q], a = []; for (let i = 0; i < 1e5; i++) a.push(v[i % 2]);`
	missingInLong   = `const s = "a".repeat(2e7);`
	longNumber      = `const n = " ".repeat(5e7) + "1";`
	bigInts         = `const x = (1n << 262000n) + 1n, y = x + 0n;`
	collidingLength = `const o = {length: 1}; for (let i = 1; i < 16000; i++) o[i * 65536 + 50] = 1;`
	deepPrototype   = `let o = {}; for (let i = 0; i < 3e5; i++) o = Object.create(o);`
)

// Отмена приходит через 300 мс после начала операции: к этому времени
// построение аргументов закончено и идёт сам встроенный цикл. Граница 3 с —
// запас на медленную машину: замеренный возврат — не больше 0,1 с.
func TestCancelStopsNativeScans(t *testing.T) {
	for _, tc := range nativeScans {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cancelled := make(chan struct{})
			host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				time.AfterFunc(300*time.Millisecond, func() { cancel(); close(cancelled) })
				return json.RawMessage(`null`), nil
			})
			done := make(chan error, 1)
			go func() {
				_, err := testEngine.Run(ctx, sandbox.Request{
					Source: tc.setup + "tools.start();" + tc.op,
					Tools:  []string{"start"},
					Host:   host,
					Limits: sandbox.Limits{Timeout: time.Hour, Memory: 112 << 20},
				})
				done <- err
			}()
			select {
			case <-cancelled:
			case err := <-done:
				t.Fatalf("the operation finished before the cancellation: %v", err)
			case <-time.After(time.Minute):
				t.Fatal("the setup did not finish within a minute")
			}
			select {
			case err := <-done:
				wantKind(t, err, sandbox.KindTimeout)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("want the cancellation as the cause, got %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("run did not stop within 3s after the cancellation")
			}
		})
	}
}

// Опросы не меняют результат операций, в которые они добавлены.
func TestPolledBuiltinsKeepResults(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{`const s = "a".repeat(1e5); [s + "b", s + "c"].indexOf(s + "c")`, `1`},
		{`const s = "a".repeat(1e5); [s + "c", s + "b", s + "c"].lastIndexOf(s + "c")`, `2`},
		{`[[1, NaN].includes(NaN), [1, NaN].indexOf(NaN), [0].includes(-0), [1n].includes(1)]`, `[true,-1,true,false]`},
		{`const s = "a".repeat(1e5); [s + "c", "b", s + "b", s, undefined, 10, 9].sort().map(x => x === undefined ? "u" : String(x).length + String(x).at(-1))`,
			`["20","19","100000a","100001b","100001c","1b","u"]`},
		{`const a = []; for (let i = 0; i < 5000; i++) a.push({k: i % 7, i}); a.sort((x, y) => x.k - y.k).every((x, i) => !i || a[i-1].k < x.k || a[i-1].k === x.k && a[i-1].i < x.i)`, `true`},
		{`const m = new Map; for (let i = 0; i < 5000; i++) { m.set("k" + i, i); m.set(i, -i); m.set((1n << 100n) + BigInt(i), i) }
			let ok = m.size === 15000; for (let i = 0; i < 5000; i++) ok &&= m.get("k" + i) === i && m.get(i) === -i && m.get((1n << 100n) + BigInt(i)) === i; ok`, `true`},
		{`const a = new Set([1, 2, 3]), b = new Set([3, 4]); [[...a.union(b)], [...a.symmetricDifference(b)], [...a.intersection(b)], [...a.difference(b)]]`, `[[1,2,3,4],[1,2,4],[3],[1,2]]`},
		{`Object.keys({b: 1, 10: 1, 9: 1, a: 1, 4294967294: 1})`, `["9","10","4294967294","b","a"]`},
		{`Reflect.ownKeys(new Proxy({}, {ownKeys: () => ["b", "a"]}))`, `["b","a"]`},
		{`let r; try { Reflect.ownKeys(new Proxy({}, {ownKeys: () => ["b", "a", "b"]})) } catch (e) { r = e.name } r`, `"TypeError"`},
		{`"xay".replace(/(?<n>a)/, "[$<n>|$<n|$$|$&]")`, `"x[a|$<n|$|a]y"`},
		{`["q\u0323\u0307".normalize("NFD") === "q\u0307\u0323".normalize("NFD"), "e\u0301".normalize("NFC") === "\u00e9", "e\u0301".localeCompare("\u00e9")]`, `[true,true,0]`},
		{`[/^(a*)\1b/.exec("aaaab")[1], /(?<=\1(a))b/.exec("aab").index, new RegExp("a".repeat(1000) + "b").test("a".repeat(2000) + "b")]`, `["aa",2,true]`},
		{`const v = Array.from({length: 3000}, (_, i) => "a" + i), names = v.join(); [new Function("var " + names + "; a2999 = 5; return () => () => eval('a2999')")()()(), new Function("return (" + names + ") => a1")()(1, 7), new Function("{ let " + names + "; if (1) { a5 = 3 } return a5 }")()]`, `[5,7,3]`},
		{`const bad = s => { try { new Function(s); return "ok" } catch (e) { return e.name } }; const names = Array.from({length: 3000}, (_, i) => "a" + i).join(); [bad("return (" + names + ", a7) => 1"), bad("'use strict'; function f(" + names + ", a7) {}"), bad("let " + names + ", a7"), bad("return (" + names + ") => 1")]`, `["SyntaxError","SyntaxError","SyntaxError","ok"]`},
		{`[/^[\u0100-\u0110a-cx]+$/.test("ab\u0105x"), /^[^a-c]$/i.test("B"), /^[\p{Lu}]+$/iu.test("aB"), /a||b/.exec("b")[0], new RegExp("(?<=" + "ab".repeat(3000) + ")c").test("ab".repeat(3000) + "c"), /^(?:(?:a{2,3})*b)+$/.test("aaaaabaab")]`, `[true,false,true,"",true,true]`},
		{`[+(" ".repeat(1e5) + "12 "), Math.max("3", " 7 ", "5"), "0x10" == 16, "12" == 12n]`, `[12,7,true,true]`},
		{`["  a b  ".trim(), "  a".trimStart(), "a  ".trimEnd(), " ".repeat(1e4).trim()]`, `["a b","a","a",""]`},
	} {
		res, err := testEngine.Run(context.Background(), sandbox.Request{Source: tc.src, Limits: sandbox.Limits{Timeout: time.Minute}})
		if err != nil {
			t.Errorf("%s: %v", tc.src, err)
			continue
		}
		if string(res.Value) != tc.want {
			t.Errorf("%s = %s, want %s", tc.src, res.Value, tc.want)
		}
	}
}

// Арифметика BigInt с опросом внутри сверяется с math/big.
func TestPolledBigIntArithmetic(t *testing.T) {
	a := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 100_003), big.NewInt(12345))
	b := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(7), 40_001), big.NewInt(1))
	for _, signs := range [][2]int64{{1, 1}, {-1, 1}, {1, -1}, {-1, -1}} {
		x := new(big.Int).Mul(a, big.NewInt(signs[0]))
		y := new(big.Int).Mul(b, big.NewInt(signs[1]))
		input, err := json.Marshal([]string{x.String(), y.String()})
		if err != nil {
			t.Fatal(err)
		}
		res, err := testEngine.Run(context.Background(), sandbox.Request{
			Source: `const [x, y] = input.map(BigInt); [x * y, x / y, x % y, x].map(String)`,
			Input:  input,
			Limits: sandbox.Limits{Timeout: time.Minute},
		})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		if err := json.Unmarshal(res.Value, &got); err != nil {
			t.Fatal(err)
		}
		quo, rem := new(big.Int).QuoRem(x, y, new(big.Int))
		want := []string{new(big.Int).Mul(x, y).String(), quo.String(), rem.String(), x.String()}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("BigInt arithmetic differs from math/big for signs %v", signs)
		}
	}
}

// Прерывание на любом из опросов внутри операции оставляет движок целым:
// рантайм освобождён без остатка, следующий запуск считает верно. Методов
// Set union, symmetricDifference и intersection здесь нет: в QuickJS-ng они
// теряют ссылку на ключ и без прерывания (движок такой экземпляр заменяет).
func TestInterruptInsidePolledBuiltinsFreesEverything(t *testing.T) {
	for _, src := range []string{
		`const s = "a".repeat(2e5), p = s + "b", q = s + "c"; const a = Array(20).fill(p); [a.indexOf(q), a.includes(q), a.lastIndexOf(q), [...a, q].sort().length, a.toSorted().length]`,
		`const s = "a".repeat(2e5), k = [s + "b", s + "c", s + "d"]; const m = new Set(k); [m.isDisjointFrom(new Set(k)), m.isSupersetOf(new Set(k)), Map.groupBy(k, x => x).size, JSON.stringify({}, k)].length`,
		`const n = " ".repeat(2e5) + "1"; [Math.max(n, n, n), +n, n == 1n, n == 1, Float64Array.of(n, n).length, String.fromCharCode(n, n)].length`,
		`const a = (1n << 60000n) - 1n, b = (1n << 30000n) - 3n; [a * b, a / b, a % b, -a / b, String(a), BigInt(String(b))].length`,
		`const k = []; for (let i = 0; i < 2000; i++) k.push("k" + i); const o = {}; for (const x of k) o[x] = 1; for (let i = 3000; i > 0; i--) o[i] = 1; [Reflect.ownKeys(new Proxy({}, {ownKeys: () => k})), Object.keys(o), {...o}, Object.assign({}, o)].length`,
		`const t = "$<".repeat(3000), m = "\u0301\u0316".repeat(2000), w = " ".repeat(1e5); ["a".replace(/(?<x>a)/, t), m.normalize("NFC"), m.localeCompare("a"), w.trim(), RegExp.escape(m), "a".anchor("\"".repeat(1e5)), new RegExp("/".repeat(1e5)).source].length`,
		`[new RegExp("a".repeat(1000) + "b").test("a".repeat(2e4)), /^(a*)\1\1b/.test("a".repeat(200)), new RegExp("(?:" + Array(9000).fill("a").join("|") + ")").test("b")].length`,
		`[JSON.parse(" ".repeat(3e5) + "[1]"), new Function("return " + "(".repeat(50) + " ".repeat(2e5) + "1" + ")".repeat(50))(), new Function(Array.from({length: 1500}, (_, i) => "let v" + i + " = " + i + "; v" + i + ";").join(""))].length`,
		`const v = Array.from({length: 1500}, (_, i) => "a" + i), names = v.join(); const f = new Function("var " + names + "; return () => () => eval('var b0, b1, b2; a7')"); const g = new Function("return (" + names + ") => 1"), h = new Function("'use strict'; let " + names + "; for (;;) { if (a1) break; " + "a2 && a3;".repeat(500) + " break } class A { #p; #q; f() { return this.#p } }"); [typeof f()(), g()(), h()].length`,
		`let c = ""; for (let i = 0; i < 300; i++) c += String.fromCharCode(256 + i * 3) + "-" + String.fromCharCode(257 + i * 3); [new RegExp("[" + c + "a".repeat(20000) + "]").test("a"), new RegExp("[a]".repeat(200), "i").test("a"), new RegExp("[\\p{L}]".repeat(50), "iu").test("a"), new RegExp("|".repeat(20000)).test("a"), new RegExp("(?<=" + "a".repeat(9000) + ")").test("a"), new RegExp("(?:".repeat(50) + "a".repeat(9000) + ")*".repeat(50)).flags].length`,
	} {
		full := mustOK(t, sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Minute}})
		polls := sandbox.LastPolls(testEngine)
		if polls < 5 {
			t.Errorf("only %d polls, the sweep proves nothing: %.60s", polls, src)
		}
		step := max(1, polls/50)
		for n := uint64(1); n <= polls; n += step {
			_, err := run(t, sandbox.WithInterruptAt(sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Minute}}, n))
			wantKind(t, err, sandbox.KindTimeout)
			if leaked := sandbox.LastLeakedBytes(testEngine); leaked != 0 {
				t.Fatalf("%d bytes leaked after an interrupt at poll %d of %d: %.60s", leaked, n, polls, src)
			}
		}
		if again := mustOK(t, sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Minute}}); string(again.Value) != string(full.Value) {
			t.Errorf("result changed after the interrupts: %.60s", src)
		}
	}
}

// Прерывание в любой точке компиляции не освобождает имена дважды: фаза меток
// выбрасывает инструкции (строка-директива, код после return) вместе с их
// именами, и повторное освобождение портило таблицу имён — вплоть до
// зависания при сносе рантайма.
func TestInterruptDuringLabelPassKeepsAtoms(t *testing.T) {
	src := `const v = Array.from({length: 1500}, (_, i) => "a" + i), names = v.join();
		new Function("'use strict'; 'dropped literal'; let " + names + "; for (;;) { if (a1) break; " + "'other literal'; a2 && a3;".repeat(500) + " break } return a1 ? typeof a2 === 'function' : a3.length; dead.code('unreachable name')");
		new Function("with (a) { " + "b1 = b2; 'one more';".repeat(300) + " }");
		(0, eval)("var " + names + "; function named1() {} 'last literal'"); 1`
	req := sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Minute}}
	mustOK(t, req)
	polls := sandbox.LastPolls(testEngine)
	for n := uint64(1); n <= polls; n++ {
		err := runBounded(t, context.Background(), sandbox.WithInterruptAt(req, n), 30*time.Second)
		wantKind(t, err, sandbox.KindTimeout)
		if leaked := sandbox.LastLeakedBytes(testEngine); leaked != 0 {
			t.Fatalf("%d bytes leaked after an interrupt at poll %d of %d", leaked, n, polls)
		}
	}
}

// Проверка имён при компиляции квадратична, а лексем в ней нет: опросы должны
// идти по работе, а не по длине текста. Считаются вопросы к хосту, без часов;
// без списания каждая компиляция обходилась сотнями вопросов на секунды работы.
func TestCompileNameChecksPollByWork(t *testing.T) {
	const names = `const names = Array.from({length: 40000}, (_, i) => "a" + i).join();`
	for name, src := range map[string]string{
		"arrow parameters":          `new Function("return (" + names + ") => 1")`,
		"strict parameters":         `new Function("'use strict'; function f(" + names + ") {}")`,
		"variables seen by eval":    `new Function("var " + names + "; return () => eval('1')")`,
		"eval in a nested function": `new Function("var " + names + "; return () => () => () => eval('1')")`,
		"regexp empty alternatives": `new RegExp("|".repeat(1e5))`,
	} {
		t.Run(name, func(t *testing.T) {
			mustOK(t, sandbox.Request{Source: names + src + "; 1", Limits: sandbox.Limits{Timeout: 5 * time.Minute, Memory: 112 << 20}})
			if polls := sandbox.LastPolls(testEngine); polls < 3000 {
				t.Fatalf("only %d polls, the work is not charged", polls)
			}
		})
	}
}
