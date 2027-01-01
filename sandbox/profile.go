package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// Profile — куда ушло время JS одного или нескольких запусков. Устройство и
// точность — docs/sandbox-profiler.md.
type Profile struct {
	// Stacks — время по различным стекам, от большего к меньшему.
	Stacks []ProfileStack
	// Samples — число отсчётов.
	Samples int
	// Sampled — время, распределённое по стекам. Вместе с Unsampled и
	// Overhead даёт Usage.JSDuration.
	Sampled time.Duration
	// Unsampled — хвост запуска после последнего отсчёта.
	Unsampled time.Duration
	// Overhead — время, которое занял сам сбор отсчётов.
	Overhead time.Duration
}

// ProfileStack — время, в которое стек вызовов был именно таким.
type ProfileStack struct {
	Frames  []ProfileFrame // от исполняемой функции к внешней
	Time    time.Duration
	Samples int
}

// ProfileFrame — кадр стека. Места заданы строкой и колонкой Request.Source,
// с единицы; колонка — в байтах.
type ProfileFrame struct {
	// Func — имя функции; пусто у безымянной и у тела AsFunction, "<eval>" у
	// кода верхнего уровня. Этапы вне JS — "(compile)", "(result)" и другие.
	Func string
	// Native — функция на C или этап вне JS: мест у неё нет.
	Native bool
	// FuncLine и FuncCol — начало функции.
	FuncLine, FuncCol int
	// Line и Col — исполняемое место: вызов или переход, которым кончился
	// измеренный отрезок.
	Line, Col int
}

// ProfileFunction — время одной функции.
type ProfileFunction struct {
	Func              string
	Native            bool
	FuncLine, FuncCol int
	Self              time.Duration // в самой функции
	Total             time.Duration // вместе с вызванными из неё
}

// Functions сводит профиль по функциям, от большего Self к меньшему.
// Функции на C с одним именем складываются.
func (p *Profile) Functions() []ProfileFunction {
	byKey := map[ProfileFunction]*ProfileFunction{}
	for _, s := range p.Stacks {
		seen := map[*ProfileFunction]bool{}
		for i, f := range s.Frames {
			key := ProfileFunction{Func: f.Func, Native: f.Native, FuncLine: f.FuncLine, FuncCol: f.FuncCol}
			fn := byKey[key]
			if fn == nil {
				fn = &key
				byKey[key] = fn
			}
			if i == 0 {
				fn.Self += s.Time
			}
			if !seen[fn] { // рекурсия: время входит в Total один раз
				seen[fn] = true
				fn.Total += s.Time
			}
		}
	}
	out := make([]ProfileFunction, 0, len(byKey))
	for _, f := range byKey {
		out = append(out, *f)
	}
	slices.SortFunc(out, func(a, b ProfileFunction) int {
		return cmp.Or(cmp.Compare(b.Self, a.Self), cmp.Compare(b.Total, a.Total), cmp.Compare(a.Func, b.Func),
			cmp.Compare(a.FuncLine, b.FuncLine), cmp.Compare(a.FuncCol, b.FuncCol))
	})
	return out
}

// Merge прибавляет профиль другого запуска того же скрипта.
func (p *Profile) Merge(o *Profile) {
	index := make(map[string]int, len(p.Stacks))
	for i, s := range p.Stacks {
		index[fmt.Sprint(s.Frames)] = i
	}
	for _, s := range o.Stacks {
		key := fmt.Sprint(s.Frames)
		i, ok := index[key]
		if !ok {
			index[key] = len(p.Stacks)
			p.Stacks = append(p.Stacks, s)
			continue
		}
		p.Stacks[i].Time += s.Time
		p.Stacks[i].Samples += s.Samples
	}
	p.sort()
	p.Samples += o.Samples
	p.Sampled += o.Sampled
	p.Unsampled += o.Unsampled
	p.Overhead += o.Overhead
}

func (p *Profile) sort() {
	slices.SortStableFunc(p.Stacks, func(a, b ProfileStack) int { return cmp.Compare(b.Time, a.Time) })
}

// profileInterval — средний промежуток между тактами.
const profileInterval = 50 * time.Microsecond

// Раскладка SandboxProfFrame (csrc/profile.h).
const (
	profFrameHead = 4 * 4
	profFrameSize = profFrameHead + 64
)

// profiler — сбор отсчётов одного запуска. Методы nil-получателя пусты:
// запуск без профиля.
//
// Горутина раз в profileInterval пишет 1 в слово tick памяти гостя, гость
// замечает его на ближайшей границе вызова или переходе и зовёт hostProfile.
// Часы остаются на стороне хоста.
type profiler struct {
	tick       *uint32
	asFunction bool
	quit       atomic.Bool
	done       chan struct{}

	stacks   map[string]*rawStack // ключ — кадры в записи гостя
	samples  int
	last     time.Duration // время JS в конце прошлого отсчёта
	sampled  time.Duration
	overhead time.Duration
}

type rawStack struct {
	time    time.Duration
	samples int
}

// acquireProfiled создаёт экземпляр, память которого не переезжает при росте:
// горутина пишет в неё по постоянному адресу.
func (e *Engine) acquireProfiled(ctx context.Context, asFunction bool) (*instance, *profiler, error) {
	if runtime.GOMAXPROCS(0) < 2 {
		return nil, nil, errors.New("sandbox: Profile needs GOMAXPROCS of at least 2")
	}
	mem := &fixedMemory{}
	inst, err := e.newInstance(experimental.WithMemoryAllocator(ctx, mem))
	if err != nil {
		return nil, nil, err
	}
	res, err := inst.mod.ExportedFunction("sb_profile_tick").Call(context.WithoutCancel(ctx))
	if err != nil {
		inst.close()
		return nil, nil, fmt.Errorf("sandbox: profile: %w", err)
	}
	return inst, &profiler{
		tick:       (*uint32)(unsafe.Pointer(&mem.buf[uint32(res[0])])),
		asFunction: asFunction,
		done:       make(chan struct{}),
		stacks:     map[string]*rawStack{},
	}, nil
}

// fixedMemory — линейная память, занятая сразу под предел движка. Большие
// срезы Go получает от ОС страницами по мере обращения.
type fixedMemory struct{ buf []byte }

func (m *fixedMemory) Allocate(_, limit uint64) experimental.LinearMemory {
	m.buf = make([]byte, limit)
	return m
}

func (m *fixedMemory) Reallocate(size uint64) []byte { return m.buf[:size] }

func (m *fixedMemory) Free() {}

// start запускает такты. compiled — время, которое запуск уже потратил на
// компиляцию для кэша байткода: она шла на другом экземпляре и без тактов,
// поэтому записывается одним отсчётом этапа "(compile)".
func (p *profiler) start(compiled time.Duration) {
	if p == nil {
		return
	}
	if compiled > 0 {
		var frame [profFrameSize]byte
		copy(frame[profFrameHead:], "(compile)")
		p.add(frame[:], compiled)
	}
	go func() {
		defer close(p.done)
		for !p.quit.Load() {
			// Случайный промежуток: ровный попадал бы в такт циклам скрипта.
			time.Sleep(profileInterval/2 + rand.N(profileInterval))
			atomic.StoreUint32(p.tick, 1)
		}
	}()
}

// stop возвращается, когда горутина больше не тронет память экземпляра.
func (p *profiler) stop() {
	if p == nil {
		return
	}
	p.quit.Store(true)
	<-p.done
}

func hostProfile(ctx context.Context, mod api.Module, stack []uint64) {
	st := stateFrom(ctx)
	if st == nil || st.prof == nil {
		return
	}
	p, now := st.prof, st.jsTime()
	raw := read(mod, uint32(stack[0]), uint32(stack[1]))
	p.add(raw, now)
	p.last = st.jsTime()
	p.overhead += p.last - now
}

// add относит время с прошлого отсчёта до now стеку raw.
func (p *profiler) add(raw []byte, now time.Duration) {
	s := p.stacks[string(raw)]
	if s == nil {
		s = &rawStack{}
		p.stacks[string(raw)] = s
	}
	s.time += now - p.last
	s.samples++
	p.samples++
	p.sampled += now - p.last
	p.last = now
}

// profile — итог сбора; nil без Request.Profile. Зовётся после подсчёта usage.
func (st *runState) profile() *Profile {
	p := st.prof
	if p == nil {
		return nil
	}
	out := &Profile{
		Samples: p.samples, Sampled: p.sampled, Overhead: p.overhead,
		Unsampled: st.usage.JSDuration - p.sampled - p.overhead,
	}
	for raw, s := range p.stacks {
		out.Stacks = append(out.Stacks, ProfileStack{Frames: p.frames([]byte(raw)), Time: s.time, Samples: s.samples})
	}
	out.sort()
	return out
}

func (p *profiler) frames(raw []byte) []ProfileFrame {
	var out []ProfileFrame
	for ; len(raw) >= profFrameSize; raw = raw[profFrameSize:] {
		u32 := func(i int) int { return int(binary.LittleEndian.Uint32(raw[i*4:])) }
		name, _, _ := bytes.Cut(raw[profFrameHead:profFrameSize], []byte{0})
		f := ProfileFrame{Func: string(name), Line: u32(0), Col: u32(1), FuncLine: u32(2), FuncCol: u32(3)}
		f.Native = f.FuncLine == 0
		f.Col = p.sourceCol(f.Line, f.Col)
		f.FuncCol = p.sourceCol(f.FuncLine, f.FuncCol)
		out = append(out, f)
	}
	if len(out) == 0 {
		return []ProfileFrame{{Func: "(engine)", Native: true}}
	}
	// Вызов обёртки AsFunction — не код пользователя.
	if n := len(out); p.asFunction && n > 1 && out[n-1].Func == "<eval>" {
		out = out[:n-1]
	}
	return out
}

// sourceCol переводит колонку QuickJS в колонку Request.Source с единицы. На
// первой строке QuickJS считает колонки с нуля (но не меньше 1), на остальных —
// с единицы; обёртка AsFunction сдвигает первую строку, сама она — начало
// исходника.
func (p *profiler) sourceCol(line, col int) int {
	if line != 1 {
		return col
	}
	if p.asFunction {
		col -= len(asFunctionPrefix)
	}
	if col <= 1 && !p.asFunction {
		return col
	}
	return max(col+1, 1)
}
