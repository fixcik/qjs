package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func write(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Минифицированный скрипт в одну строку: горячее место видно по функции,
// колонке и куску исходника.
func TestPrintsHotPlacesOfAMinifiedScript(t *testing.T) {
	script := write(t, "s.js", `const т="ё";const fold=s=>s.normalize("NFD").length;let n=0;const x=input.text.repeat(3e4);for(let i=0;i<4;i++)n+=fold(x);return n`)
	inputs := write(t, "in.jsonl", `{"input":{"text":"й ё "},"now":"2026-12-30T09:05:00Z"}`+"\n\n"+`{"input":{"text":"é ё "},"now":"0001-01-01T00:00:00Z"}`+"\n")
	folded := filepath.Join(t.TempDir(), "out.folded")
	var out bytes.Buffer
	if err := run([]string{"-folded", folded, script, inputs}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`2 runs, 0 failed`,
		`(?m)^ *\d+\.\d% .* native +normalize`,
		`(?m)^ *\d+\.\d% .* 1:\d+ +fold › normalize +.*s=>s\.»normalize\("NFD"\)`,
	} {
		if !regexp.MustCompile(want).MatchString(out.String()) {
			t.Errorf("no match for %s in:\n%s", want, out.String())
		}
	}
	data, err := os.ReadFile(folded)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\(body\);fold:1:\d+;normalize \d+$`).Match(data) {
		t.Errorf("unexpected folded stacks:\n%s", data)
	}
}

// Неудачный запуск тоже даёт профиль, но о нём сказано.
func TestReportsFailedRuns(t *testing.T) {
	script := write(t, "s.js", `for (let i = 0; i < 1e5; i++) {} if (input) throw new Error("boom")`)
	inputs := write(t, "in.jsonl", `{"input":1}`+"\n"+`{"input":0}`)
	var out bytes.Buffer
	if err := run([]string{script, inputs}, &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "2 runs, 1 failed") || !strings.Contains(s, "line 1: sandbox: script: Error: boom") {
		t.Errorf("the failure is not reported:\n%s", s)
	}
}

func TestSnippetMarksThePlace(t *testing.T) {
	lines := []string{"", "const текст = a.b(c)", "x\ty"}
	for _, c := range []struct {
		line, col int
		want      string
	}{
		{2, 22, "const текст = a.»b(c)"},
		{3, 1, "»x y"},
		{3, 99, "x y»"},
		{9, 1, ""},
	} {
		if got := snippet(lines, c.line, c.col); got != c.want {
			t.Errorf("snippet(%d:%d) = %q, want %q", c.line, c.col, got, c.want)
		}
	}
}
