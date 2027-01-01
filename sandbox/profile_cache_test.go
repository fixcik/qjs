package sandbox_test

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// runProfiled — запуск с профилем на движке e; ошибку скрипта проверяет тест.
func runProfiled(t *testing.T, e *sandbox.Engine, req sandbox.Request) sandbox.Result {
	t.Helper()
	req.Profile = true
	if req.Limits.Timeout == 0 {
		req.Limits.Timeout = time.Minute
	}
	res, _ := e.Run(context.Background(), req)
	if res.Profile == nil {
		t.Fatal("no profile in the result")
	}
	return res
}

func timeIn(p *sandbox.Profile, name string) (d time.Duration) {
	for _, s := range p.Stacks {
		if s.Frames[0].Func == name {
			d += s.Time
		}
	}
	return d
}

func checkProfileSum(t *testing.T, res sandbox.Result) {
	t.Helper()
	p := res.Profile
	if sum := p.Sampled + p.Unsampled + p.Overhead; sum != res.Usage.JSDuration {
		t.Errorf("profile parts give %v, want JSDuration %v", sum, res.Usage.JSDuration)
	}
	var stacks time.Duration
	for _, s := range p.Stacks {
		stacks += s.Time
	}
	if stacks != p.Sampled {
		t.Errorf("stacks give %v, want Sampled %v", stacks, p.Sampled)
	}
}

// Компиляция при промахе идёт на отдельном экземпляре без тактов, но в
// JSDuration входит: в профиле это время этапа "(compile)", а не того, на
// который пришёлся первый отсчёт.
func TestProfileChargesCacheMissToCompile(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: 32 << 20})
	req := sandbox.Request{Source: strings.Repeat("(function (a, b) { return a * 2 + b });\n", 2e4) + "1"}

	miss := runProfiled(t, e, req)
	if _, _, compiled := sandbox.CacheStats(e); compiled != 1 || !sandbox.LastFromBytecode(e) {
		t.Fatalf("want a miss that runs its own bytecode: compiled %d, from bytecode %v", compiled, sandbox.LastFromBytecode(e))
	}
	checkProfileSum(t, miss)

	hit := runProfiled(t, e, req)
	if _, _, compiled := sandbox.CacheStats(e); compiled != 1 || !sandbox.LastFromBytecode(e) {
		t.Fatalf("want a hit: compiled %d, from bytecode %v", compiled, sandbox.LastFromBytecode(e))
	}
	checkProfileSum(t, hit)

	t.Logf("miss %v: %+v", miss.Usage.JSDuration, miss.Profile.Functions())
	t.Logf("hit  %v: %+v", hit.Usage.JSDuration, hit.Profile.Functions())
	if compile, before := timeIn(miss.Profile, "(compile)"), timeIn(miss.Profile, "(context)"); compile < 3*before {
		t.Errorf("miss: (compile) got %v and (context) %v, want the compilation in (compile)", compile, before)
	}
}

// Срок вышел на компиляции для кэша: до скрипта дело не дошло, а время в
// профиле есть.
func TestProfileOfInterruptedCacheCompilation(t *testing.T) {
	e := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	src := strings.Repeat("(function (a, b) { return a * 2 + b });\n", 2e4)
	res := runProfiled(t, e, sandbox.WithInterruptAt(sandbox.Request{Source: src}, 3))
	if res.Error == nil || res.Error.Kind != sandbox.KindTimeout {
		t.Fatalf("want a timeout, got %+v", res.Error)
	}
	if entries, _, compiled := sandbox.CacheStats(e); entries != 0 || compiled != 1 {
		t.Fatalf("want an interrupted compilation left out of the cache: %d entries, compiled %d", entries, compiled)
	}
	checkProfileSum(t, res)
	if timeIn(res.Profile, "(compile)") == 0 {
		t.Errorf("no compile time in the profile: %+v", res.Profile.Stacks)
	}
}

// Таблицы строк в байткоде те же, что после разбора текста: места в профиле
// не зависят от того, откуда взят скрипт.
func TestProfilePositionsFromBytecode(t *testing.T) {
	cached := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	plain := newTestEngine(t, sandbox.Options{})
	const tail = `const x = "й ё ".repeat(5e4);
for (let i = 0; i < 4; i++) heavy(x);`
	for name, c := range map[string]struct {
		src        string
		asFunction bool
		heavyLine  int // строка вызова normalize
		bodyLine   int // строка вызова heavy
	}{
		"script":   {"const заголовок = 1;\n\nconst heavy = (s) => {\n  return заголовок && s.normalize(\"NFD\").length;\n};\n" + tail, false, 4, 7},
		"function": {"const заголовок = 1; function heavy(s) { return s.normalize(\"NFD\").length }\n" + tail, true, 1, 3},
		"one line": {"const заголовок = 1; function heavy(s) { return s.normalize(\"NFD\").length } " + strings.ReplaceAll(tail, "\n", " "), true, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			req := sandbox.Request{Source: c.src, AsFunction: c.asFunction}
			want := normalizeStack(t, runProfiled(t, plain, req).Profile)
			if want[1].Func != "heavy" || want[1].Line != c.heavyLine || want[2].Line != c.bodyLine {
				t.Fatalf("compiled from the source: want heavy at line %d called from line %d, got %+v", c.heavyLine, c.bodyLine, want)
			}
			at := strings.Split(c.src, "\n")[c.heavyLine-1][want[1].Col-1:]
			if !strings.HasPrefix(at, "normalize(") {
				t.Fatalf("heavy is at column %d, source there: %.20q", want[1].Col, at)
			}
			for _, pass := range []string{"miss", "hit"} {
				got := normalizeStack(t, runProfiled(t, cached, req).Profile)
				if !sandbox.LastFromBytecode(cached) {
					t.Fatalf("%s: the script was compiled from the source", pass)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s:\n got %+v\nwant %+v", pass, got, want)
				}
			}
		})
	}
}

// normalizeStack — стек с normalize наверху: normalize < heavy < тело.
func normalizeStack(t *testing.T, p *sandbox.Profile) []sandbox.ProfileFrame {
	t.Helper()
	for _, s := range p.Stacks {
		if s.Frames[0].Func == "normalize" && len(s.Frames) == 3 {
			return s.Frames
		}
	}
	t.Fatalf("normalize is not in the profile: %+v", p.Stacks)
	return nil
}

// Профиль не влияет на байткод в кэше, а кэш — на исход запуска с профилем.
func TestProfileAndCacheKeepOutcomes(t *testing.T) {
	plain := newTestEngine(t, sandbox.Options{})
	cached := newTestEngine(t, sandbox.Options{PoolSize: 1, BytecodeCacheBytes: testCacheBytes})
	reference := newTestEngine(t, sandbox.Options{BytecodeCacheBytes: testCacheBytes})
	for name, src := range cacheScripts {
		t.Run(name, func(t *testing.T) {
			r := sandbox.Request{
				Source: src, Input: []byte(`{"q":"x"}`), Tools: []string{"echo", "fail"}, Host: echoHost(),
				Now: time.UnixMilli(1700000000123), Seed: 7,
				Limits: sandbox.Limits{Memory: 8 << 20, Timeout: time.Minute},
			}
			want, wantUsage := outcomeOf(t, plain, r)
			for _, pass := range []struct {
				name    string
				profile bool
			}{{"profiled miss", true}, {"profiled hit", true}, {"plain hit", false}} {
				r.Profile = pass.profile
				got, usage := outcomeOf(t, cached, r)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s:\n got %+v\nwant %+v", pass.name, got, want)
				}
				if d := diff(usage.PeakMemoryBytes, wantUsage.PeakMemoryBytes); d > 4096 {
					t.Fatalf("%s: peak memory %d, want about %d", pass.name, usage.PeakMemoryBytes, wantUsage.PeakMemoryBytes)
				}
			}
			r.Profile = false
			outcomeOf(t, reference, r)
			code, ok := sandbox.CachedBytecode(cached, r)
			wantCode, wantOK := sandbox.CachedBytecode(reference, r)
			if ok != wantOK || !bytes.Equal(code, wantCode) {
				t.Errorf("bytecode of a profiled miss differs from a plain one: %d and %d bytes", len(code), len(wantCode))
			}
		})
	}
}
