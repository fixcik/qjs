package sandbox_test

import (
	"encoding/json"
	"testing"
	"time"
	"unicode"

	"github.com/fixcik/qjs/sandbox"
)

// Класс из восьми и больше диапазонов хранит карту начала Unicode, короткий —
// только диапазоны. Один и тот же набор символов, записанный большим классом и
// перебором коротких, обязан совпадать на обоих путях.
const regexpClasses = `
let seed = 20270102;
const rnd = n => { seed = (seed * 1103515245 + 12345) % 2147483648; return Math.floor(seed / 2147483648 * n) };
const esc = c => c > 0xffff ? "\\u{" + c.toString(16) + "}" : "\\u" + c.toString(16).padStart(4, "0");
const probes = [];
for (let c = 0; c < 0x620; c++) probes.push(String.fromCodePoint(c));
for (const c of [0x1e9e, 0x1c80, 0x212a, 0x2126, 0x2de0, 0xd83d, 0xffff]) probes.push(String.fromCharCode(c));
const bad = [];
let compared = 0;
for (let n = 0; n < 48; n++) {
	const u = n % 2 ? "u" : "", i = n % 4 > 1 ? "i" : "", astral = u && n % 3 == 0;
	const parts = [];
	for (let k = 0, from = rnd(40); k < 14; k++) {
		const to = from + rnd(30);
		parts.push(esc(from) + "-" + esc(to));
		from = to + 2 + rnd(120);
	}
	if (astral) parts.push(esc(0x1f600) + "-" + esc(0x1f610));
	const small = [];
	for (let k = 0; k < parts.length; k += 3) small.push("[" + parts.slice(k, k + 3).join("") + "]");
	const big = parts.join(""), any = "(?:" + small.join("|") + ")", f = i + u;
	const pairs = [
		["^[" + big + "]$", "^" + any + "$"],
		["^[" + big + "]+$", "^" + any + "+$"],
		["^[^" + big + "]$", "^(?!" + any + ")[^]$"],
		["[" + big + "]", any],
		["(?<=[" + big + "])$", "(?<=" + any + ")$"],
	].map(p => p.map(s => new RegExp(s, f)));
	for (const c of astral ? [...probes, "\u{1f600}", "\u{1f611}", "\u{10ffff}"] : probes) {
		for (const [a, b] of pairs) {
			compared++;
			if (a.test(c) !== b.test(c)) bad.push([c.codePointAt(0).toString(16), a.flags, a.source.slice(0, 80)]);
		}
	}
}
({bad: bad.slice(0, 5), count: bad.length, compared})`

func TestRegExpClassMapMatchesRanges(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: regexpClasses, Limits: sandbox.Limits{Timeout: time.Minute}})
	var out struct {
		Bad             json.RawMessage
		Count, Compared int
	}
	if err := json.Unmarshal(res.Value, &out); err != nil {
		t.Fatal(err)
	}
	if out.Count > 0 || out.Compared < 300000 {
		t.Fatalf("%d of %d comparisons differ: %s", out.Count, out.Compared, out.Bad)
	}
}

// Классы Unicode сверены с таблицами Go: это независимый источник.
func TestRegExpUnicodeClassesMatchGoTables(t *testing.T) {
	for class, in := range map[string]func(rune) bool{
		`\p{L}`:  unicode.IsLetter,
		`\P{L}`:  func(r rune) bool { return !unicode.IsLetter(r) },
		`\p{Lu}`: unicode.IsUpper,
		`\p{Ll}`: unicode.IsLower,
		`\p{N}`:  unicode.IsNumber,
		`\p{P}`:  unicode.IsPunct,
		`\p{M}`:  unicode.IsMark,
	} {
		pattern, _ := json.Marshal(class)
		res := mustOK(t, sandbox.Request{Source: `
			const r = new RegExp(` + string(pattern) + `, "u"), got = [];
			for (let c = 0; c < 0x520; c++) if (r.test(String.fromCharCode(c))) got.push(c);
			got`})
		var got []rune
		if err := json.Unmarshal(res.Value, &got); err != nil {
			t.Fatal(err)
		}
		has := make(map[rune]bool, len(got))
		for _, c := range got {
			has[c] = true
		}
		for c := rune(0); c < 0x520; c++ {
			if c == 0x295 {
				continue // его категорию меняли между версиями Unicode
			}
			if has[c] != in(c) {
				t.Errorf("%s: U+%04X matched %v, Go says %v", class, c, has[c], in(c))
			}
		}
	}
}
