// Команда qjsprofile исполняет скрипт песочницы на записанных входах и
// печатает, где он тратит время (docs/sandbox-profiler.md).
//
//	go run ./cmd/qjsprofile [-n повторы] [-top строк] [-body=false] [-folded файл] script.js [inputs.jsonl]
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fixcik/qjs/sandbox"
)

func main() {
	// Такты шлёт отдельный поток, он нужен и на машине с одним процессором.
	runtime.GOMAXPROCS(max(2, runtime.GOMAXPROCS(0)))
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "qjsprofile:", err)
		os.Exit(1)
	}
}

// record — строка файла входов. Ответов тулов в ней нет: скрипт, который зовёт
// tools, на первом вызове получит TypeError.
type record struct {
	Input json.RawMessage `json:"input"`
	Now   time.Time       `json:"now"`
}

func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("qjsprofile", flag.ContinueOnError)
	repeat := fs.Int("n", 1, "how many times to run every input")
	top := fs.Int("top", 25, "rows per table")
	body := fs.Bool("body", true, "run the script as an async function body (Request.AsFunction)")
	folded := fs.String("folded", "", "write folded stacks for a flame graph to this file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return errors.New("usage: qjsprofile [flags] script.js [inputs.jsonl]")
	}
	source, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	records := []record{{}}
	if fs.NArg() == 2 {
		if records, err = readRecords(fs.Arg(1)); err != nil {
			return err
		}
	}
	profile, err := profileAll(string(source), *body, records, *repeat, out)
	if err != nil {
		return err
	}
	printFunctions(out, profile, *top)
	printPlaces(out, profile, strings.Split(string(source), "\n"), *top)
	if *folded != "" {
		return os.WriteFile(*folded, foldedStacks(profile), 0o600)
	}
	return nil
}

func readRecords(path string) ([]record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []record
	r := bufio.NewReader(f)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n') // строки бывают в мегабайты: Scanner их не берёт
		if len(strings.TrimSpace(string(line))) > 0 {
			var rec record
			if jerr := json.Unmarshal(line, &rec); jerr != nil {
				return nil, fmt.Errorf("%s:%d: %w", path, n, jerr)
			}
			if rec.Now.Before(time.Unix(0, 0)) {
				rec.Now = time.Time{} // нулевое время записи — часы не заданы
			}
			out = append(out, rec)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func profileAll(source string, body bool, records []record, repeat int, out io.Writer) (*sandbox.Profile, error) {
	ctx := context.Background()
	engine, err := sandbox.NewEngine(ctx, sandbox.Options{})
	if err != nil {
		return nil, err
	}
	defer engine.Close(ctx)
	sum := &sandbox.Profile{}
	var js time.Duration
	failed, failures := 0, ""
	for range repeat {
		for i, rec := range records {
			res, err := engine.Run(ctx, sandbox.Request{
				Source: source, AsFunction: body, Input: rec.Input, Now: rec.Now, Seed: 1, Profile: true,
				Limits: sandbox.Limits{Timeout: time.Minute, Memory: 112 << 20, MaxResultBytes: 64 << 20, MaxLogBytes: sandbox.NoLog},
			})
			if res.Profile == nil {
				return nil, err
			}
			if err != nil {
				if failed++; failed <= 3 {
					failures += fmt.Sprintf("  line %d: %v\n", i+1, err)
				}
			}
			js += res.Usage.JSDuration
			sum.Merge(res.Profile)
		}
	}
	runs := repeat * len(records)
	fmt.Fprintf(out, "%d runs, %d failed, JS time %v (%v per run), %d samples, unsampled %.1f%%\n%s",
		runs, failed, js.Round(time.Microsecond), (js / time.Duration(max(runs, 1))).Round(time.Microsecond),
		sum.Samples, percent(sum.Unsampled, js), failures)
	return sum, nil
}

func percent(part, whole time.Duration) float64 {
	return 100 * float64(part) / float64(max(whole, 1))
}

func printFunctions(out io.Writer, p *sandbox.Profile, top int) {
	fmt.Fprintf(out, "\nFunctions\n%6s %9s %6s %9s  %-10s %s\n", "self", "", "total", "", "defined", "function")
	for i, f := range p.Functions() {
		if i == top {
			break
		}
		at := "native"
		if !f.Native {
			at = fmt.Sprintf("%d:%d", f.FuncLine, f.FuncCol)
		}
		fmt.Fprintf(out, "%5.1f%% %9s %5.1f%% %9s  %-10s %s\n",
			percent(f.Self, p.Sampled), ms(f.Self), percent(f.Total, p.Sampled), ms(f.Total), at,
			funcName(sandbox.ProfileFrame{Func: f.Func, Native: f.Native, FuncLine: f.FuncLine, FuncCol: f.FuncCol}))
	}
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2fms", float64(d)/1e6) }

// funcName — имя для человека: у безымянной функции есть только её начало.
func funcName(f sandbox.ProfileFrame) string {
	switch {
	case f.Func == "<eval>" || f.Func == "" && f.FuncLine == 1 && f.FuncCol == 1:
		return "(body)"
	case f.Func == "":
		return fmt.Sprintf("(anonymous %d:%d)", f.FuncLine, f.FuncCol)
	}
	return f.Func
}

// place — место в JS и цепочка функций на C, которую оно вызвало. Время
// обратного вызова JS из функции на C относится уже к его собственному месту.
type place struct {
	line, col int
	chain     string
}

func placeOf(s sandbox.ProfileStack) place {
	var chain []string
	var at sandbox.ProfileFrame
	for _, f := range s.Frames {
		chain = append(chain, funcName(f))
		if !f.Native {
			at = f
			break
		}
	}
	slices.Reverse(chain)
	return place{at.Line, at.Col, strings.Join(chain, " › ")}
}

func printPlaces(out io.Writer, p *sandbox.Profile, lines []string, top int) {
	times := map[place]time.Duration{}
	for _, s := range p.Stacks {
		times[placeOf(s)] += s.Time
	}
	places := make([]place, 0, len(times))
	for pl := range times {
		places = append(places, pl)
	}
	slices.SortFunc(places, func(a, b place) int {
		return cmp.Or(cmp.Compare(times[b], times[a]), cmp.Compare(a.line, b.line), cmp.Compare(a.col, b.col), cmp.Compare(a.chain, b.chain))
	})
	fmt.Fprintf(out, "\nPlaces (self time; » marks the place in the source)\n%6s %9s  %-10s %-44s %s\n", "self", "", "line:col", "function › native calls", "source")
	for _, pl := range places[:min(top, len(places))] {
		at := "-"
		if pl.line > 0 {
			at = fmt.Sprintf("%d:%d", pl.line, pl.col)
		}
		fmt.Fprintf(out, "%5.1f%% %9s  %-10s %-44s %s\n", percent(times[pl], p.Sampled), ms(times[pl]), at, pl.chain, snippet(lines, pl.line, pl.col))
	}
}

// Сколько символов исходника показывать до и после места.
const (
	snippetBefore = 24
	snippetAfter  = 56
)

func snippet(lines []string, line, col int) string {
	if line < 1 || line > len(lines) {
		return ""
	}
	text := lines[line-1]
	at := min(max(col-1, 0), len(text))
	for at > 0 && at < len(text) && !utf8.RuneStart(text[at]) {
		at--
	}
	before, after := []rune(text[:at]), []rune(text[at:])
	before = before[max(0, len(before)-snippetBefore):]
	after = after[:min(len(after), snippetAfter)]
	return strings.TrimSpace(strings.ReplaceAll(string(before)+"»"+string(after), "\t", " "))
}

// foldedStacks — запись для flamegraph.pl, speedscope и подобных: стек от
// внешней функции через точку с запятой и время в микросекундах.
func foldedStacks(p *sandbox.Profile) []byte {
	var b strings.Builder
	for _, s := range p.Stacks {
		for i, f := range slices.Backward(s.Frames) {
			name := funcName(f)
			if !f.Native && name != "(body)" {
				name += fmt.Sprintf(":%d:%d", f.FuncLine, f.FuncCol)
			}
			b.WriteString(name)
			if i > 0 {
				b.WriteByte(';')
			}
		}
		fmt.Fprintf(&b, " %d\n", s.Time.Microseconds())
	}
	return []byte(b.String())
}
