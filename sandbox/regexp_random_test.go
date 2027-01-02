package sandbox_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// regexpDifferential сравнивает быстрый поиск с медленным на случайных
// шаблонах и строках. Медленный путь — тот же движок без ускорений:
//   - липкая регулярка, которую пробуют на каждой позиции по очереди, не
//     проходит через отсев по первому символу;
//   - собственное свойство exec отключает циклы без массива-результата.
//
// Возвращает расхождения и число сравнений.
const regexpDifferential = `
let seed = input;
const rnd = n => { seed = (seed * 1103515245 + 12345) % 2147483648; return Math.floor(seed / 2147483648 * n) };
const pick = a => a[rnd(a.length)];
const chars = ["a", "b", "A", "Б", "б", "ё", "Ё", "1", "_", " ", "\n", "-", "😀", "\ud83d", "\ude00", "ß", "ſ", "K", "İ", "\u2028", "ї", "ѡ", "|"];
const atoms = ["a", "b", "б", "Ё", "ї", "ѡ", ".", "\\d", "\\w", "\\s", "\\S", "\\W", "[^a]", "[a-c]", "[а-яё]", "[^]", "😀", "ß", "k", "\\n", "\\|", "[😀б]", "[^\\n|]"];
const unicode = ["\\p{L}", "\\P{L}", "\\p{Lu}", "[\\p{L}\\d]", "\\u{1F600}"];
const quants = ["", "", "", "*", "+", "?", "*?", "+?", "{2}", "{1,2}", "{0,3}", "{2,}", "{0}"];
function pattern(depth, u) {
	let s = "";
	for (let n = 1 + rnd(depth + 1); n--;) {
		const k = rnd(depth > 0 ? 15 : 9);
		let t;
		if (k < 9) t = u && rnd(3) == 0 ? pick(unicode) : pick(atoms);
		else if (k == 9) { s += pick(["^", "$", "\\b", "\\B"]); continue }
		else if (k == 10) t = "(" + pattern(depth - 1, u) + ")";
		else if (k == 11) t = "(?:" + pattern(depth - 1, u) + ")";
		else if (k == 12) t = "(?:" + pattern(depth - 1, u) + "|" + pattern(depth - 1, u) + ")";
		else if (k == 13) { s += pick(["(?=", "(?!", "(?<=", "(?<!"]) + pattern(depth - 1, u) + ")"; continue }
		else { s += "\\1"; continue }
		s += t + pick(quants);
	}
	return rnd(4) == 0 ? s + "|" + (rnd(3) ? pattern(0, u) : "") : s;
}
const text = () => { let s = ""; for (let n = rnd(12); n--;) s += pick(chars).repeat(rnd(6) == 0 ? rnd(5) : 1); return s };
const show = m => m && JSON.stringify([m.index, [...m].map(x => x === undefined ? 0 : x)]);
function bySteps(src, flags, s) {
	const r = new RegExp(src, flags + "y");
	for (let i = 0; i <= s.length; i += flags.includes("u") && s.codePointAt(i) > 0xffff ? 2 : 1) {
		r.lastIndex = i;
		const m = r.exec(s);
		if (m) return m;
	}
	return null;
}
const bad = [];
let compared = 0;
for (let i = 0; i < 250; i++) {
	let flags = "";
	for (const f of "ims") if (rnd(3) == 0) flags += f;
	if (rnd(3) == 0) flags += "u";
	const src = pattern(2, flags.includes("u"));
	let plain, global;
	try { plain = new RegExp(src, flags); global = new RegExp(src, flags + "g") } catch { continue }
	const slow = new RegExp(src, flags + "g"), slowPlain = new RegExp(src, flags);
	slow.exec = slowPlain.exec = function (s) { return RegExp.prototype.exec.call(this, s) };
	const slowSplit = new RegExp(src, flags);
	slowSplit.constructor = {[Symbol.species]: function (r, f) { const c = new RegExp(r, f); c.exec = slow.exec; return c }};
	for (let j = 0; j < 4; j++) {
		const s = text(), lim = rnd(3) ? undefined : rnd(4);
		const pairs = {
			exec: [show(plain.exec(s)), show(bySteps(src, flags, s))],
			test: [plain.test(s), slowPlain.test(s)],
			match: [s.match(global), s.match(slow)],
			replace: [s.replace(global, "Ж"), s.replace(slow, "Ж")],
			"delete": [s.replace(global, ""), s.replace(slow, "")],
			"replace one": [s.replace(plain, "Ж"), s.replace(slowPlain, "Ж")],
			split: [s.split(plain, lim), s.split(slowSplit, lim)],
			lastIndex: [[global.test(s), global.lastIndex], [slow.test(s), slow.lastIndex]],
		};
		global.lastIndex = slow.lastIndex = 0;
		for (const op in pairs) {
			compared++;
			const [a, b] = pairs[op].map(v => JSON.stringify(v, (_, x) => x === undefined ? 0 : x));
			if (a !== b) bad.push({op, src, flags, s, fast: a, slow: b});
		}
	}
}
({bad, compared})`

func TestRegExpFastPathsMatchSlowOnes(t *testing.T) {
	for seed := 1; seed <= 20; seed++ {
		res := mustOK(t, sandbox.Request{
			Source: regexpDifferential,
			Input:  json.RawMessage(fmt.Sprint(seed * 7919)),
			Limits: sandbox.Limits{Timeout: time.Minute},
		})
		var out struct {
			Bad      []json.RawMessage
			Compared int
		}
		if err := json.Unmarshal(res.Value, &out); err != nil {
			t.Fatal(err)
		}
		if out.Compared < 5000 {
			t.Fatalf("seed %d: only %d comparisons, the generator is broken", seed, out.Compared)
		}
		if len(out.Bad) > 0 {
			t.Fatalf("seed %d: %d of %d comparisons differ, first %s", seed, len(out.Bad), out.Compared, out.Bad[0])
		}
	}
}
