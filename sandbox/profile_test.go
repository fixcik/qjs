package sandbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// profiled исполняет запрос с профилем; срок большой, чтобы не мешать замеру.
func profiled(t *testing.T, req sandbox.Request) sandbox.Result {
	t.Helper()
	req.Profile = true
	if req.Limits.Timeout == 0 {
		req.Limits.Timeout = time.Minute
	}
	res, err := testEngine.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Profile == nil {
		t.Fatal("no profile in the result")
	}
	return res
}

// share — доля функции name в собственном времени профиля.
func share(p *sandbox.Profile, name string) float64 {
	var d time.Duration
	for _, s := range p.Stacks {
		if s.Frames[0].Func == name {
			d += s.Time
		}
	}
	return float64(d) / float64(p.Sampled)
}

func TestProfileIsOffByDefault(t *testing.T) {
	if res := mustOK(t, sandbox.Request{Source: `1`}); res.Profile != nil {
		t.Fatalf("want no profile, got %+v", res.Profile)
	}
}

// Один долгий вызов на C без единого опроса внутри получает всё своё время.
func TestProfileChargesLongNativeCalls(t *testing.T) {
	for _, c := range []struct{ name, src string }{
		{"normalize", `const s = "й ё ".repeat(5e4).normalize("NFD"); for (let i = 0; i < 3; i++) s.normalize("NFC"); 1`},
		{"sort", `Array.from({length: 3e5}, (_, i) => i * 7919 % 300007).sort().length`},
		{"test", `/(\p{L}+\s)+\d/u.test("слово ".repeat(300)); 1`},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := profiled(t, sandbox.Request{Source: c.src}).Profile
			got := share(p, c.name)
			if c.name == "test" {
				got += share(p, "exec") // RegExp.prototype.test зовёт exec
			}
			if got < 0.6 {
				t.Fatalf("want most of the time in %s, got %.2f of %v: %+v", c.name, got, p.Sampled, p.Functions())
			}
		})
	}
}

// mixedScript — части с разным поведением: чистый цикл, тяжёлая регулярка,
// долгие вызовы normalize и частые мелкие вызовы JS. Границы частей отмечает
// tools.mark.
const mixedScript = `
function pureLoop() { let s = 0; for (let i = 0; i < 4e5; i++) { s = (s * 31 + i) % 1000003 } return s }
function regex() { let n = 0; const s = "Слово раз, два 12; ".repeat(300); for (let i = 0; i < 12; i++) n += s.match(/\p{L}+/gu).length; return n }
function normal() { const s = "й ё é ".repeat(1e4); let n = 0; for (let i = 0; i < 4; i++) n += s.normalize("NFD").length; return n }
function inc(x) { return x + 1 }
function small() { let n = 0; for (let i = 0; i < 2e5; i++) n = inc(n); return n }
for (let round = 0; round < 5; round++) for (const part of [pureLoop, regex, normal, small]) {
	tools.mark(part.name); part(); tools.mark("")
}`

// Доли частей в профиле — те же, что намерил секундомер хоста в этом же
// запуске. На загруженной машине ОС снимает с процессора то гостя, то горутину
// тактов, и отдельная попытка бывает неточной; систематический перекос
// провалит все.
func TestProfileSharesMatchTheStopwatch(t *testing.T) {
	var problems []string
	for range 5 {
		if problems = compareWithStopwatch(t); len(problems) == 0 {
			return
		}
	}
	t.Errorf("no attempt matched the stopwatch; the last one: %q", problems)
}

func compareWithStopwatch(t *testing.T) (problems []string) {
	watch := map[string]time.Duration{}
	var current string
	var since time.Time
	host := sandbox.HostFunc(func(_ context.Context, _ string, args json.RawMessage) (json.RawMessage, error) {
		if current != "" {
			watch[current] += time.Since(since)
		}
		if err := json.Unmarshal(args, &current); err != nil {
			return nil, err
		}
		since = time.Now()
		return json.RawMessage(`null`), nil
	})
	res := profiled(t, sandbox.Request{Source: mixedScript, Tools: []string{"mark"}, Host: host})
	p := res.Profile
	var total time.Duration
	for _, d := range watch {
		total += d
	}
	self, totals := map[string]float64{}, map[string]float64{}
	for _, f := range p.Functions() {
		self[f.Func] += float64(f.Self) / float64(p.Sampled)
		totals[f.Func] += float64(f.Total) / float64(p.Sampled)
	}
	t.Logf("samples %d, sampled %v, unsampled %v, overhead %v, JS time %v", p.Samples, p.Sampled, p.Unsampled, p.Overhead, res.Usage.JSDuration)
	for _, part := range []string{"pureLoop", "regex", "normal", "small"} {
		want, got := float64(watch[part])/float64(total), totals[part]
		t.Logf("%-9s stopwatch %5.1f%%, profile %5.1f%%", part, want*100, got*100)
		if got < want-0.04 || got > want+0.04 {
			problems = append(problems, fmt.Sprintf("%s: profile %.3f, stopwatch %.3f", part, got, want))
		}
	}
	// Время normalize лежит на нём самом, а не на вызвавшем его JS, и функция
	// без ветвлений и вызовов внутри тоже видна.
	for _, c := range []struct {
		leaf, caller string
		least        float64
	}{{"normalize", "normal", 0.9}, {"inc", "small", 0.15}} {
		t.Logf("%s is %.0f%% of %s", c.leaf, self[c.leaf]/totals[c.caller]*100, c.caller)
		if self[c.leaf] < c.least*totals[c.caller] {
			problems = append(problems, fmt.Sprintf("%s holds %.3f of %.3f in %s", c.leaf, self[c.leaf], totals[c.caller], c.caller))
		}
	}
	return problems
}

// Места — в координатах исходника пользователя: строка и колонка в байтах,
// обёртка AsFunction вычтена, кириллица раньше по строке колонку не сбивает.
func TestProfilePositionsPointIntoTheSource(t *testing.T) {
	src := `const заголовок="Текст";function heavy(s){return s.normalize("NFD").length}let n=0;const x="й ё ".repeat(5e4);for(let i=0;i<4;i++)n+=heavy(x);return n`
	p := profiled(t, sandbox.Request{Source: src, AsFunction: true}).Profile
	for _, s := range p.Stacks {
		if s.Frames[0].Func != "normalize" {
			continue
		}
		if !s.Frames[0].Native || len(s.Frames) != 3 {
			t.Fatalf("want normalize < heavy < body, got %+v", s.Frames)
		}
		heavy, body := s.Frames[1], s.Frames[2]
		if heavy.Func != "heavy" || heavy.Line != 1 || !strings.HasPrefix(src[heavy.Col-1:], "normalize(") {
			t.Errorf("heavy at %d:%d, source there: %.20q", heavy.Line, heavy.Col, src[heavy.Col-1:])
		}
		if !strings.HasPrefix(src[heavy.FuncCol-1:], "function heavy") {
			t.Errorf("heavy is defined at %d, source there: %.20q", heavy.FuncCol, src[heavy.FuncCol-1:])
		}
		if body.Func != "" || !strings.HasPrefix(src[body.Col-1:], "x)") {
			t.Errorf("body at %d:%d, source there: %.20q", body.Line, body.Col, src[body.Col-1:])
		}
		return
	}
	t.Fatalf("normalize is not in the profile: %+v", p.Stacks)
}

// Профиль не меняет ни итог, ни вывод, ни стек ошибки, ни расход памяти.
func TestProfileDoesNotChangeOutcomes(t *testing.T) {
	for name, req := range map[string]sandbox.Request{
		"value":     {Source: `const a = []; for (let i = 0; i < 1e5; i++) a.push(Math.random()); [a.reduce((x, y) => x + y), Date.now(), new Date()]`, Seed: 7, Now: time.Unix(1e9, 0)},
		"logs":      {Source: `for (let i = 0; i < 100; i++) console.log("line", i, [i].map(x => x + 1)); undefined`},
		"async":     {Source: `let n = 0; for (let i = 0; i < 2e4; i++) n += await (async x => { await null; return x })(i); return n`, AsFunction: true},
		"generator": {Source: `function* g() { for (let i = 0; i < 1e5; i++) yield i } let n = 0; for (const x of g()) n += x; n`},
		"throw":     {Source: "function f(n) { if (n === 0) throw new TypeError('bad');\n f(n - 1) }\nfor (let i = 0; i < 1e5; i++) Math.abs(i);\nf(5)"},
		"syntax":    {Source: `let let = 1`},
		"stack":     {Source: `let d = 0; function f() { d++; f() } try { f() } catch (e) { console.log(d, e.message) } f()`},
		"memory":    {Source: `const a = []; for (;;) a.push("x".repeat(1000) + a.length)`, Limits: sandbox.Limits{Memory: 4 << 20, Timeout: time.Minute}},
		"globals":   {Source: `Object.getOwnPropertyNames(globalThis)`},
	} {
		t.Run(name, func(t *testing.T) {
			if req.Limits.Timeout == 0 {
				req.Limits.Timeout = time.Minute
			}
			plain, plainErr := testEngine.Run(context.Background(), req)
			req.Profile = true
			prof, profErr := testEngine.Run(context.Background(), req)
			if prof.Profile == nil {
				t.Fatal("no profile in the result")
			}
			if !reflect.DeepEqual(plainErr, profErr) {
				t.Errorf("errors differ:\n off %#v\n on  %#v", plainErr, profErr)
			}
			if string(plain.Value) != string(prof.Value) || !reflect.DeepEqual(plain.Logs, prof.Logs) {
				t.Errorf("output differs:\n off %.200s %.200q\n on  %.200s %.200q", plain.Value, plain.Logs, prof.Value, prof.Logs)
			}
			if plain.Usage.PeakMemoryBytes != prof.Usage.PeakMemoryBytes {
				t.Errorf("peak memory differs: off %d, on %d", plain.Usage.PeakMemoryBytes, prof.Usage.PeakMemoryBytes)
			}
		})
	}
}

// Время тулов хоста в профиль не входит, а отсчёты в сумме дают время JS.
func TestProfileTimeIsJSTime(t *testing.T) {
	host := sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		time.Sleep(100 * time.Millisecond)
		return json.RawMessage(`1`), nil
	})
	res := profiled(t, sandbox.Request{
		Source: `let n = tools.slow(); for (let i = 0; i < 3e5; i++) n += i; n`,
		Tools:  []string{"slow"}, Host: host,
	})
	p := res.Profile
	if sum := p.Sampled + p.Unsampled + p.Overhead; sum != res.Usage.JSDuration {
		t.Errorf("sampled %v + unsampled %v + overhead %v = %v, want JSDuration %v", p.Sampled, p.Unsampled, p.Overhead, sum, res.Usage.JSDuration)
	}
	if res.Usage.BridgeDuration < 100*time.Millisecond {
		t.Errorf("bridge time %v, want the sleep in it", res.Usage.BridgeDuration)
	}
	var stacks time.Duration
	for _, s := range p.Stacks {
		stacks += s.Time
	}
	if stacks != p.Sampled {
		t.Errorf("stacks give %v, want Sampled %v", stacks, p.Sampled)
	}
}

// Экземпляр профильного запуска в пул не попадает и из пула не берётся.
func TestProfiledRunsStayOutOfThePool(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	for i, req := range []sandbox.Request{{Source: `1`}, {Source: `1`, Profile: true}, {Source: `1`}} {
		if _, err := e.Run(context.Background(), req); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if n := sandbox.InstancesCreated(e); n != 2 {
		t.Fatalf("want the pooled instance and the profiled one (2 created), got %d", n)
	}
}

// Память растёт под профилем: адрес флага такта не меняется.
func TestProfileSurvivesMemoryGrowth(t *testing.T) {
	p := profiled(t, sandbox.Request{Source: `const a = []; for (let i = 0; i < 3e5; i++) a.push({i}); a.length`}).Profile
	if p.Samples < 20 {
		t.Fatalf("want samples through the growth, got %d in %v", p.Samples, p.Sampled)
	}
}

// Такты шлёт соседний поток: на одном P он не получил бы времени, пока идёт
// скомпилированный wasm, и профиль вышел бы пустым молча.
func TestProfileNeedsASecondP(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	if _, err := testEngine.Run(context.Background(), sandbox.Request{Source: `1`, Profile: true}); err == nil {
		t.Fatal("want an error with GOMAXPROCS=1")
	}
}

func TestProfileMergeAndFunctions(t *testing.T) {
	leaf := sandbox.ProfileFrame{Func: "leaf", Line: 2, Col: 3}
	rec := sandbox.ProfileFrame{Func: "rec", Line: 5, Col: 1}
	rec2 := sandbox.ProfileFrame{Func: "rec", Line: 6, Col: 1}
	a := &sandbox.Profile{Samples: 2, Sampled: 30, Unsampled: 1, Overhead: 2, Stacks: []sandbox.ProfileStack{
		{Frames: []sandbox.ProfileFrame{leaf, rec, rec2}, Time: 10, Samples: 1},
		{Frames: []sandbox.ProfileFrame{rec}, Time: 20, Samples: 1},
	}}
	b := &sandbox.Profile{Samples: 1, Sampled: 5, Unsampled: 3, Overhead: 4, Stacks: []sandbox.ProfileStack{
		{Frames: []sandbox.ProfileFrame{leaf, rec, rec2}, Time: 5, Samples: 1},
	}}
	var sum sandbox.Profile
	sum.Merge(a)
	sum.Merge(b)
	if sum.Samples != 3 || sum.Sampled != 35 || sum.Unsampled != 4 || sum.Overhead != 6 || len(sum.Stacks) != 2 {
		t.Fatalf("merged: %+v", sum)
	}
	got := sum.Functions()
	want := []sandbox.ProfileFunction{
		{Func: "rec", Self: 20, Total: 35}, // рекурсия считается один раз
		{Func: "leaf", Self: 15, Total: 15},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("functions:\n got %+v\nwant %+v", got, want)
	}
}
