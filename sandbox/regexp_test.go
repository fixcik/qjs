package sandbox_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// regexpCases — поведение регулярок, которое ускорения не должны менять:
// переопределённые свойства, подклассы, species, изменённый прототип.
// Каждый случай идёт в своём запуске. Ожидания сверены с Node.js, кроме двух:
// порядок свойств результата exec у QuickJS свой, а V8 читает sticky раньше
// unicodeSets вопреки спецификации.
var regexpCases = []struct{ name, source, want string }{
	// flags читает свойства, а не байткод, как только их можно подменить.
	{"flags of every letter", `["", "d", "g", "i", "m", "s", "u", "v", "y", "ygimsd", "dgimsuy"].map(f => new RegExp("a", f).flags)`,
		`["","d","g","i","m","s","u","v","y","dgimsy","dgimsuy"]`},
	{"own flag property", `const r = /a/g; Object.defineProperty(r, "ignoreCase", {value: 1}); r.flags`, `"gi"`},
	{"own property deleted again", `const r = /a/g; r.x = 1; delete r.x; r.flags`, `"g"`},
	{"replaced getter", `Object.defineProperty(RegExp.prototype, "global", {get: () => false}); /a/gi.flags`, `"i"`},
	{"getter of another flag", `const d = Object.getOwnPropertyDescriptor(RegExp.prototype, "sticky"); Object.defineProperty(RegExp.prototype, "global", d); [/a/g.flags, /a/y.flags]`, `["","gy"]`},
	{"flag replaced by a value", `Object.defineProperty(RegExp.prototype, "hasIndices", {value: true}); /a/g.flags`, `"dg"`},
	{"deleted getter", `delete RegExp.prototype.global; /a/gm.flags`, `"m"`},
	{"deleted getters and a new property", `for (const k of ["dotAll", "sticky", "unicode", "global"]) delete RegExp.prototype[k]; RegExp.prototype.extra = 1; /a/gimsuy.flags`, `"im"`},
	{"renamed getter", `const d = Object.getOwnPropertyDescriptor(RegExp.prototype, "global"); delete RegExp.prototype.global; Object.defineProperty(RegExp.prototype, "foo", d); [/a/g.flags, /a/g.foo]`, `["",true]`},
	{"order of flag reads", `const log = []; const r = /a/; for (const k of ["hasIndices", "global", "ignoreCase", "multiline", "dotAll", "unicode", "unicodeSets", "sticky"]) Object.defineProperty(r, k, {get() { log.push(k); return true }}); [r.flags, log.join()]`,
		`["dgimsuvy","hasIndices,global,ignoreCase,multiline,dotAll,unicode,unicodeSets,sticky"]`},
	{"flags of a plain object", `Object.getOwnPropertyDescriptor(RegExp.prototype, "flags").get.call({global: 1, sticky: "y"})`, `"gy"`},
	{"flags of the prototype", `RegExp.prototype.flags`, `""`},
	{"changed prototype of one regexp", `const r = /a/g; Object.setPrototypeOf(r, {get global() { return 0 }, flags: "own"}); const get = Object.getOwnPropertyDescriptor(RegExp.prototype, "flags").get; [r.flags, get.call(r)]`, `["own",""]`},
	{"subclass flag", `class R extends RegExp { get global() { return true } } [new R("a").flags, "aa".replace(new R("a", "g"), "b")]`, `["g","bb"]`},

	// Копия регулярки с явными флагами: тот же шаблон, свой lastIndex.
	{"copies are independent", `const a = /a/g, b = new RegExp(a, "g"), c = new RegExp(a, "g"); b.test("aa"); [a === b, a.lastIndex, b.lastIndex, c.lastIndex]`, `[false,0,1,0]`},
	{"same pattern, other flags", `const src = "A."; ["", "i", "s", "is", ""].map(f => new RegExp(src, f).test("a\n") + "," + new RegExp(src, f).test("ab"))`, `["false,false","false,true","false,false","true,true","false,false"]`},
	{"narrow and wide patterns", `[new RegExp("\u00e9").test("é"), new RegExp("\u0439").test("й"), new RegExp("9\u0004").test("й")]`, `[true,true,false]`},
	{"patterns differ in the tail", `Array.from({length: 200}, (_, i) => new RegExp("item" + i % 100 + "$", "u").test("item" + i % 100)).every(Boolean)`, `true`},
	{"recompiled during construction", `const r = /a/g; const c = new RegExp(r, {toString() { r.compile("b", "i"); return "i" }}); [String(c), c.test("A"), c.test("B"), String(r)]`, `["/a/i",true,false,"/b/i"]`},
	{"compile changes the match", `const r = /a/g; const c = new RegExp(r, "g"); r.compile("b", "g"); ["ab".replace(r, "-"), "ab".replace(c, "-"), "ab".replace(new RegExp(r, "g"), "+")]`, `["a-","-b","a+"]`},
	{"named groups of a copy", `const r = /(?<y>\d+)/g; [..."1 22".matchAll(r)].map(m => m.groups.y)`, `["1","22"]`},
	{"errors are not cached", `[1, 2].map(() => { try { new RegExp("(", "g") } catch (e) { return e.name } }).concat([1, 2].map(() => { try { new RegExp("a", "gg") } catch (e) { return e.name } }))`, `["SyntaxError","SyntaxError","SyntaxError","SyntaxError"]`},
	{"pattern used as a key", `const o = {}; for (let i = 0; i < 300; i++) { const p = "k" + i; new RegExp(p, "g"); o[new RegExp(p, "g").source] = i } [Object.keys(o).length, o.k299]`, `[300,299]`},

	// species и подменённый конструктор.
	{"species of matchAll", `const r = /a/g; r.constructor = {[Symbol.species]: function (p, f) { return new RegExp("b", f) }}; [..."abb".matchAll(r)].map(m => m[0])`, `["b","b"]`},
	{"species of split", `const r = /a/; r.constructor = {[Symbol.species]: function (p, f) { return new RegExp("b", f) }}; "abc".split(r)`, `["a","c"]`},
	{"lastIndex of the species splitter", `let s; const r = /,/; r.constructor = {[Symbol.species]: function (p, f) { return s = new RegExp(p, f) }}; [..."a,b,c".split(r), s.lastIndex]`, `["a","b","c",0]`},
	{"lastIndex of the species splitter at the limit", `let s; const r = /,/; r.constructor = {[Symbol.species]: function (p, f) { return s = new RegExp(p, f) }}; [..."a,b,c".split(r, 1), s.lastIndex]`, `["a",2]`},
	{"subclass exec in split", `let n = 0; class R extends RegExp { exec(s) { n++; return super.exec(s) } } ["a1b2".split(new R("\\d")), n]`, `[["a","b",""],4]`},

	// Подменённый exec: алгоритмы обязаны звать его.
	{"own exec", `const r = /a/g; let n = 0; r.exec = function (s) { n++; return RegExp.prototype.exec.call(this, s) }; ["aba".replace(r, "-"), "aba".match(r).length, r.test("a"), n]`, `["-b-",2,true,7]`},
	{"prototype exec", `const e = RegExp.prototype.exec; let n = 0; RegExp.prototype.exec = function (s) { n++; return e.call(this, s) }; ["aba".replace(/a/g, ""), "a b".split(/ /), /a/.test("a"), "aa".match(/a/g).length, n]`, `["b",["a","b"],true,2,10]`},
	{"exec getter", `let n = 0; const e = RegExp.prototype.exec; Object.defineProperty(RegExp.prototype, "exec", {get() { n++; return e }}); [/a/.test("a"), "aa".replace(/a/g, "b"), n]`, `[true,"bb",4]`},
	{"exec is not callable", `RegExp.prototype.exec = 1; ["aa".replace(/a/g, "b"), /a/.test("a")]`, `["bb",true]`},
	{"exec returns garbage", `const r = /a/; r.exec = () => 1; try { r.test("a") } catch (e) { e.name }`, `"TypeError"`},
	{"exec replaced by limit", `const e = RegExp.prototype.exec; let n = 0; ["a b c".split(/ /, {valueOf() { RegExp.prototype.exec = function (s) { n++; return e.call(this, s) }; return 9 }}), n]`, `[["a","b","c"],5]`},
	{"exec replaced by replacement", `const e = RegExp.prototype.exec; let n = 0; ["aa".replace(/a/g, {toString() { RegExp.prototype.exec = function (s) { n++; return e.call(this, s) }; return "b" }}), n]`, `["bb",3]`},

	// lastIndex виден скрипту и бывает любым.
	{"lastIndex after each call", `const g = /a/g, y = /a/y, p = /a/; const s = "ba a"; const out = []; for (const r of [g, y, p]) { r.lastIndex = 1; out.push(r.test(s), r.lastIndex, r.test(s), r.lastIndex); r.lastIndex = 1; s.replace(r, "-"); out.push(r.lastIndex); r.lastIndex = 1; s.match(r); out.push(r.lastIndex); r.lastIndex = 1; s.split(r); s.matchAll; out.push(r.lastIndex) } out`,
		`[true,2,true,4,0,0,1,true,2,false,0,2,2,1,true,1,true,1,1,1,1]`},
	{"lastIndex past the end", `[/a/g, /a/y, /a/].map(r => { r.lastIndex = 9; return [r.test("a"), r.lastIndex] })`, `[[false,0],[false,0],[true,9]]`},
	{"lastIndex is not an integer", `const r = /a/g; const out = []; for (const v of [-5, 1.9, "1", null, NaN, {valueOf: () => 1}]) { r.lastIndex = v; out.push([r.test("aba"), r.lastIndex]) } out`, `[[true,1],[true,3],[true,3],[true,1],[true,1],[true,3]]`},
	{"frozen regexps", `const t = f => { try { return f() } catch (e) { return e.name } }; const g = Object.freeze(/a/g), p = Object.freeze(/a/); [t(() => g.test("a")), t(() => "a".replace(g, "b")), t(() => "a".match(g)), t(() => p.test("a")), t(() => "a".replace(p, "b")), t(() => "a b".split(Object.freeze(/ /g)))]`,
		`["TypeError","TypeError","TypeError",true,"b",["a","b"]]`},
	{"lastIndex in a sticky replace", `const r = /a/y; r.lastIndex = 1; ["aab".replace(r, "-"), r.lastIndex, "aab".replace(r, "-"), r.lastIndex]`, `["a-b",2,"aab",0]`},
	{"sticky global replace", `["aaba".replace(/a/gy, "-"), "baa".replace(/a/gy, "-"), "aaba".match(/a/gy)]`, `["--ba","baa",["a","a"]]`},
	{"flags disagree with the regexp", `const r = /a/g; Object.defineProperty(r, "flags", {value: ""}); ["aa".replace(r, "b"), r.lastIndex, "aa".match(r).index]`, `["ba",1,1]`},

	// Результат exec.
	{"shape of a result", `const m = /(?<x>b)(c)?/d.exec("abd"); [Object.keys(m), Object.getOwnPropertyNames(m), m.length, m.index, m.input, Object.getPrototypeOf(m) === Array.prototype, Array.isArray(m), {...m.groups}, m.indices, 2 in m, m[2] === undefined]`,
		`[["0","1","2","groups","index","input","indices"],["0","1","2","length","groups","index","input","indices"],3,1,"abd",true,true,{"x":"b"},[[1,2],[1,2],null],true,true]`},
	{"results are independent", `const a = /b/.exec("ab"), b = /b/.exec("ab"); a.index = 7; a.extra = 1; delete a.input; a.push("z"); Object.freeze(a); [b.index, "extra" in b, b.input, b.length, Object.isFrozen(b), a.length, a.index]`, `[1,false,"ab",1,false,2,7]`},
	{"array prototype setters", `let n = 0; for (const k of [0, 1, "index", "input", "groups"]) Object.defineProperty(Array.prototype, k, {set() { n++ }, configurable: true}); const m = /(a)/.exec("a"), s = "a-b".split(/-/), g = "aa".match(/a/g); [m[0], m[1], m.index, s, g, n]`, `["a","a",0,["a","b"],["a","a"],0]`},

	// Подстановки и границы.
	{"replacement patterns", "['$', '$$', '$&', '$1', '$0', '[$`|$\\']', '$<n>'].map(r => 'xay'.replace(/(?<n>a)/, r))", "[\"x$y\",\"x$y\",\"xay\",\"xay\",\"x$0y\",\"x[x|y]y\",\"xay\"]"},
	{"empty matches", `["ab".replace(/x*/g, "-"), "😀".replace(/(?:)/g, "-").length, "😀".replace(/(?:)/gu, "-"), "ab".match(/x*/g), "😀a".split(/(?:)/u), "😀".split(/(?:)/).length]`, `["-a-b-",5,"-😀-",["","",""],["😀","a"],2]`},
	{"split", `["".split(/a/), "".split(/(?:)/), "abc".split(/b/, 1), "abc".split(/b/, 0), "abc".split(/b/, -1), "a1b2".split(/(\d)/), "a1b2".split(/(\d)(x)?/, 3), "abc".split(/$/), ",a,".split(/,/), "aXbxc".split(/x/i), "aab".split(/(?<=a)/), "a,b".split(/^|,/)]`,
		`[[""],[],["a"],[],["a","c"],["a","1","b","2",""],["a","1",null],["abc"],["","a",""],["a","b","c"],["a","a","b"],["a","b"]]`},
	{"anchors", `[/^b/.test("ab"), /^b/m.test("a\nb"), /(^b)/.exec("ab"), /^b|a/.exec("ca").index, /(?:^a)?b/.exec("cb").index, /(?:^b)*c/.exec("bbc").index, /(?<=^a)b/.exec("ab").index, /(?:^|,)b/.exec("a,b").index]`, `[false,true,null,1,1,2,1,1]`},
	{"first character of a search", `[/б+/iu.exec("aaБб").index, /[б-г]x/i.exec("бВX").index, /\p{Lu}/u.exec("😀 ab Я").index, /\u{1F600}/u.exec("\ud83d 😀").index, /\ud83d/u.exec("😀"), /\ud83d/.exec("a😀").index, /[^]$/.exec("ab").index, /a{0}b/.exec("ab").index, /(?!a)./.exec("ab").index]`, `[2,1,6,2,null,1,1,1,1]`},
	{"groups of failed attempts are cleared", `[/(a)?b|c/.exec("a c"), /(?:(a)|(b))+c/.exec("abaXbc")].map(m => [...m])`, `[["c",null],["bc",null,"b"]]`},
	// Байты "ㄱㄱ" начинаются с байтов "11": кэш обязан различать ширину.
	{"wide pattern with the bytes of a narrow one",
		`[new RegExp("\u3131\u3131").test("11"), new RegExp("11").test("11"), new RegExp("11").test("\u3131\u3131")]`,
		`[false,true,false]`},
	{"flags of the prototype that contradict the regexp",
		`(() => { let f = ""; Object.defineProperty(RegExp.prototype, "flags", {get() { return f }, configurable: true}); const g = /a/g, one = "aaa".replace(g, "b"), last = g.lastIndex; f = "g"; const y = /a/y; return [one, last, "aab".replace(y, "c"), y.lastIndex] })()`,
		`["baa",1,"ccb",0]`},
	{"attributes of result properties",
		`(() => { const d = Object.entries(Object.getOwnPropertyDescriptors(/(?<x>a)/d.exec("ba"))).map(([k, v]) => k + (v.writable ? "w" : "") + (v.enumerable ? "e" : "") + (v.configurable ? "c" : "")).sort(); const m = /a/.exec("a"); m.extra = 1; delete m.index; m.push("b"); return [d, m.length, Object.keys(m), /a/.exec("a").index, Object.getPrototypeOf(/(?<x>a)/.exec("a").groups)] })()`,
		`[["0wec","1wec","groupswec","indexwec","indiceswec","inputwec","lengthw"],2,["0","1","groups","input","extra"],0,null]`},
	{"reference to a group of a failed attempt", `/\1(a)b/.exec("aab").index`, `1`},
	{"greedy repeats", `[/a{2,3}/.exec("aaaa")[0], /a{2}/.exec("a"), /[а-я]{1,}ы/.exec("словаы!")[0], /\s*$/.exec("a  ").index, /.*b/.exec("a\nabb")[0], /(?:ab)+/.exec("xababa")[0], /\S+?x/.exec("aaxx")[0]]`, `["aaa",null,"словаы",1,"abb","abab","aax"]`},
	{"case folding", `[..."ЀЁЏАЯяѐёџѠѡ"].map(c => ["А", "ё", "џ", "я", "ѡ", "[а-я]", "[Ѐ-Џ]"].map(p => +new RegExp(p, "i").test(c) + 2 * new RegExp(p, "iu").test(c)).join(""))`,
		`["0000003","0300003","0030003","3000030","0003030","0003030","0000003","0300003","0030003","0000300","0000300"]`},

	// normalize возвращает ту же строку, только если она уже в NFC.
	{"normalize", `["ёлка", "е\u0308", "и\u0306 №", "\u0483", "a\u0301", "\u212b", "—«»₽№", "\u1100\u1161", "\ud800", "é", "中"].map(s => [s.normalize(), s.normalize("NFC"), s.normalize("NFD").length, s.normalize("NFKC").length].map(x => typeof x === "string" ? [...x].map(c => c.codePointAt(0).toString(16)).join() : x).join(" "))`,
		`["451,43b,43a,430 451,43b,43a,430 5 4","451 451 2 1","439,20,2116 439,20,2116 4 4","483 483 1 1","e1 e1 2 1","c5 c5 2 1","2014,ab,bb,20bd,2116 2014,ab,bb,20bd,2116 5 6","ac00 ac00 2 1","d800 d800 1 1","e9 e9 2 1","4e2d 4e2d 1 1"]`},
	{"normalize with a bad form", `["nfc", "", null].map(f => { try { return "я".normalize(f) } catch (e) { return e.name } })`, `["RangeError","RangeError","RangeError"]`},
}

func TestRegExpBehaviour(t *testing.T) {
	for _, tc := range regexpCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(mustOK(t, sandbox.Request{Source: tc.source}).Value); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// Быстрый путь normalize отвечает только за символы, которым NFC безразличен
// и рядом с любыми соседями. Длинный путь включает иероглиф в начале строки.
func TestNormalizeFastPathMatchesTheTable(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `
		const bad = [], all = [];
		for (let c = 1; c < 0x2200; c++) all.push(String.fromCharCode(c));
		const check = s => s.normalize() === ("中" + s).normalize().slice(1);
		for (const c of all) if (!check(c) || !check("и" + c) || !check(c + "\u0306")) bad.push(c.charCodeAt(0));
		for (const a of all.slice(0, 0x530)) { let s = ""; for (const b of all.slice(0, 0x530)) s += a + b; if (!check(s)) bad.push(a.charCodeAt(0)) }
		bad`, Limits: sandbox.Limits{Timeout: 30 * time.Second}})
	if string(res.Value) != "[]" {
		t.Fatalf("the fast path changes the result for %s", res.Value)
	}
}

// Один шаблон с одними флагами компилируется за запуск один раз, сколько бы
// регулярок из него ни строилось. Литерал в тексте — ещё одна компиляция.
func TestRegExpIsCompiledOnce(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		want         uint32
	}{
		{"matchAll of a literal", `for (let i = 0; i < 50; i++) [..."a1".matchAll(/\d/g)]`, 1},
		{"split by a literal", `for (let i = 0; i < 50; i++) "a1".split(/\d/)`, 2},
		{"constructor from a string", `for (let i = 0; i < 50; i++) new RegExp("a" + (i % 5), "g")`, 5},
		{"other flags are another entry", `for (let i = 0; i < 50; i++) new RegExp("a", i % 2 ? "g" : "i")`, 2},
		{"compile", `const r = /b/; for (let i = 0; i < 50; i++) r.compile("a", "g")`, 2},
		// Длинные шаблоны в кэш не идут: один такой вытеснил бы все остальные.
		{"long pattern", `const p = "a".repeat(40000); for (let i = 0; i < 3; i++) new RegExp(p)`, 3},
		// Больше 64 разных шаблонов по кругу: кэш ограничен и не растёт.
		{"more patterns than entries", `for (let i = 0; i < 200; i++) new RegExp("a" + (i % 100))`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustOK(t, sandbox.Request{Source: tc.source})
			if got := sandbox.LastRegExpCompiles(testEngine); got != tc.want {
				t.Fatalf("compiled %d times, want %d", got, tc.want)
			}
		})
	}
}

// Память кэша — запас движка: у предела он сбрасывается, и скрипт, который
// помещался в предел без кэша, помещается и с ним.
func TestRegExpCacheYieldsMemory(t *testing.T) {
	const fill = `for (let i = 0; i < 60; i++) new RegExp("x".repeat(600) + i);`
	const big = `"y".repeat(400000).length`
	plain := mustOK(t, sandbox.Request{Source: big}).Usage.PeakMemoryBytes
	limits := sandbox.Limits{Memory: plain + 24<<10}
	res, err := run(t, sandbox.Request{Source: fill + big, Limits: limits})
	if err != nil || string(res.Value) != "400000" {
		t.Fatalf("the cache took the memory of the script: %s %v", res.Value, err)
	}
	// Тот же объём, но занятый скриптом, в предел не помещается.
	_, err = run(t, sandbox.Request{Source: `const keep = []; for (let i = 0; i < 60; i++) keep.push("x".repeat(600) + i);` + big, Limits: limits})
	wantKind(t, err, sandbox.KindMemory)
}

// Отказ по памяти и срок на каждом шаге регулярок не портят рантайм.
func TestRegExpFailuresDoNotLeak(t *testing.T) {
	const source = `
		const s = "абв bbx ёЁ b ".repeat(3), out = [];
		for (const f of ["u", "gu", "giu", "uy"]) {
			const r = new RegExp("(\\p{L}|b+)(?<q>x)?\\s*", f);
			out.push(r.test(s), s.match(r), s.replace(r, "-"), s.split(r), s.replace(r, (m, a) => a), s.normalize());
			if (f.includes("g")) out.push([...s.matchAll(r)].length);
			for (let i = 0; i < 70; i++) new RegExp("a" + i, f).exec("a" + i);
		}
		out`
	full := mustOK(t, sandbox.Request{Source: source})
	polls := sandbox.LastPolls(testEngine)
	step := max(polls/150, 1)
	for n := uint64(1); n <= polls; n += step {
		res, err := run(t, sandbox.WithInterruptAt(sandbox.Request{Source: source}, n))
		if err == nil {
			t.Fatalf("interrupt at poll %d of %d was lost: %s", n, polls, res.Value)
		}
		wantKind(t, err, sandbox.KindTimeout)
		if leaked := sandbox.LastLeakedBytes(testEngine); leaked != 0 {
			t.Fatalf("interrupt at poll %d leaked %d bytes", n, leaked)
		}
	}
	for mem := uint64(sandbox.MinMemory); mem < full.Usage.PeakMemoryBytes+8<<10; mem += 3 << 10 {
		res, err := run(t, sandbox.Request{Source: source, Limits: sandbox.Limits{Memory: mem}})
		if leaked := sandbox.LastLeakedBytes(testEngine); leaked != 0 {
			t.Fatalf("limit %d leaked %d bytes", mem, leaked)
		}
		if err != nil {
			wantKind(t, err, sandbox.KindMemory)
		} else if string(res.Value) != string(full.Value) {
			t.Fatalf("limit %d changed the result", mem)
		}
	}
}

// Встроенные циклы регулярок не возвращаются в интерпретатор на каждом
// совпадении, но срок спрашивают не реже раза в несколько совпадений.
func TestRegExpLoopsPollTheDeadline(t *testing.T) {
	const n = 20000
	for _, op := range []string{`s.replace(/a/g, "")`, `s.replace(/a/g, "b")`, `s.match(/a/g)`, `s.split(/a/)`, `s.replace(/a/g, () => "b")`, `[...s.matchAll(/a/g)]`} {
		mustOK(t, sandbox.Request{Source: fmt.Sprintf(`const s = "a".repeat(%d); %s; 0`, n, op)})
		if polls := sandbox.LastPolls(testEngine); polls < n/20 {
			t.Errorf("%s: %d polls for %d matches", op, polls, n)
		}
	}
}
