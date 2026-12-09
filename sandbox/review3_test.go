package sandbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// canary проверяет, что куча экземпляра цела после опасного скрипта.
const canary = `(() => {
const a = []; for (let i = 0; i < 2000; i++) a.push((i * 7919) % 1000);
a.sort((x, y) => x - y);
const m = new Map(); for (let i = 0; i < 500; i++) m.set("k" + i, i);
let s = 0; for (const [k, v] of m) s += v;
const j = JSON.parse(JSON.stringify({x: [1, 2, {y: "z"}], s}));
return [a[0], a[1999], s, j.x[2].y, (2n ** 100n).toString(), "x".repeat(1000).length];
})()`

const canaryWant = `[0,999,124750,"z","1267650600228229401496703205376",1000]`

func checkCanary(t *testing.T, e *sandbox.Engine) {
	t.Helper()
	res, err := e.Run(context.Background(), sandbox.Request{Source: canary, Limits: sandbox.Limits{Timeout: 5 * time.Second}})
	if err != nil || string(res.Value) != canaryWant {
		t.Fatalf("instance is damaged: %s %v", res.Value, err)
	}
}

// Типизированный массив после ArrayBuffer.prototype.transfer не должен
// видеть ни освобождённую, ни переданную новому буферу память.
func TestTransferDetachesTypedArrays(t *testing.T) {
	for _, src := range []string{
		`const ab = new ArrayBuffer(1 << 20); const t = new Uint8Array(ab); ab.transfer(8); [t.length, t[0], t[100]]`,
		`const ab = new ArrayBuffer(1 << 20); const t = new Uint8Array(ab); ab.transfer(8); for (let i = 0; i < 1000; i++) t[i] = 255; [t.length, t[5]]`,
		`const ab = new ArrayBuffer(64); const t = new Uint8Array(ab); const nb = ab.transfer(); t[0] = 7; [t.length, new Uint8Array(nb)[0]]`,
		`const ab = new ArrayBuffer(64); const t = new Float64Array(ab); ab.transferToFixedLength(8); [t.length, t[3]]`,
		`const ab = new ArrayBuffer(64, {maxByteLength: 128}); const t = new Uint8Array(ab); ab.transfer(16); [t.length, t[0]]`,
	} {
		t.Run(src, func(t *testing.T) {
			res := mustOK(t, sandbox.Request{Source: src})
			if !strings.HasPrefix(string(res.Value), "[0,") {
				t.Fatalf("the old typed array still sees memory: %s", res.Value)
			}
		})
	}
	_, err := run(t, sandbox.Request{Source: `const b = new ArrayBuffer(8); b.transfer(2**32 + 8).byteLength`})
	se := wantKind(t, err, sandbox.KindScript)
	if !strings.Contains(se.Message, "RangeError") {
		t.Fatalf("want a RangeError, got %q", se.Message)
	}
	// Отказ до отсоединения: буфер и его массив остаются целыми.
	res := mustOK(t, sandbox.Request{Source: `const b = new ArrayBuffer(8); const t = new Uint8Array(b); t[7] = 9;
try { b.transfer(2**32 + 8) } catch (e) {} [b.byteLength, t.length, t[7]]`})
	if string(res.Value) != "[8,8,9]" {
		t.Fatalf("buffer after a refused transfer: %s", res.Value)
	}
}

// Атака из ревью: второй запуск на том же экземпляре ищет данные первого
// через висячий типизированный массив.
func TestNoCrossRunReadThroughTransfer(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	in, _ := json.Marshal(map[string]any{"secret": "VICTIM-SECRET-" + strings.Repeat("Q", 20)})
	if _, err := e.Run(context.Background(), sandbox.Request{Source: `const p = []; for (let i = 0; i < 2000; i++) p.push(input.secret + i); p.join("|").length`, Input: in}); err != nil {
		t.Fatal(err)
	}
	res, err := e.Run(context.Background(), sandbox.Request{Source: `
const ab = new ArrayBuffer(48 << 20);
const t = new Uint8Array(ab);
ab.transfer(8);
let found = -1;
for (let i = 0; i + 13 < t.length && found < 0; i++) if (t[i] === 86 && t[i + 1] === 73 && t[i + 2] === 67) found = i;
[t.length, found]`, Limits: sandbox.Limits{Timeout: 20 * time.Second}})
	if err != nil || string(res.Value) != "[0,-1]" {
		t.Fatalf("attacker saw memory: %s %v", res.Value, err)
	}
	checkCanary(t, e)
}

// Отказ роста массива областей видимости при разборе: раньше pop_scope уводил
// уровень в -1, и add_scope_var писал за границу массива.
func TestParserScopeGrowthFailure(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	for _, c := range []struct {
		src    string
		limits sandbox.Limits
	}{
		{`const s = "{const a = [1]; (() => a)}".repeat(30000); eval(s)`, sandbox.Limits{Timeout: 50 * time.Millisecond}},
		{`const s = "{const a = [1]; (() => a)}".repeat(30000); eval(s)`, sandbox.Limits{Timeout: 50 * time.Millisecond, Memory: 112 << 20}},
		{`eval("if (0) {}".repeat(5e6))`, sandbox.Limits{}},
	} {
		t.Run(c.src, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				_, err := e.Run(context.Background(), sandbox.Request{Source: c.src, Limits: c.limits})
				done <- err
			}()
			select {
			case err := <-done:
				var se *sandbox.Error
				if err != nil && !errors.As(err, &se) {
					t.Fatalf("engine failure: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("run did not stop within 10s")
			}
			checkCanary(t, e)
		})
	}
}

// Ожидания посчитаны math/big, а не QuickJS.
func TestBigIntAsUintN(t *testing.T) {
	pow := func(n uint) *big.Int { return new(big.Int).Lsh(big.NewInt(1), n) }
	sub := func(a, b *big.Int) *big.Int { return new(big.Int).Sub(a, b) }
	one := big.NewInt(1)
	for _, c := range []struct {
		expr string
		want *big.Int
	}{
		{`BigInt.asUintN(64, -1n)`, sub(pow(64), one)},
		{`BigInt.asUintN(65, -1n)`, sub(pow(65), one)},
		{`BigInt.asUintN(200, -1n)`, sub(pow(200), one)},
		{`BigInt.asUintN(31, -1n)`, sub(pow(31), one)},
		{`BigInt.asUintN(32, -1n)`, sub(pow(32), one)},
		{`BigInt.asUintN(32, 2n ** 32n + 2n ** 31n)`, pow(31)},
		{`BigInt.asUintN(100, -(2n ** 70n))`, sub(pow(100), pow(70))},
		{`BigInt.asUintN(70, 2n ** 80n + 3n)`, big.NewInt(3)},
		{`BigInt.asUintN(3, 13n)`, big.NewInt(5)},
		{`BigInt.asUintN(64, 5n)`, big.NewInt(5)},
		{`BigInt.asUintN(0, -5n)`, big.NewInt(0)},
		{`BigInt.asIntN(64, 2n ** 63n)`, new(big.Int).Neg(pow(63))},
		{`BigInt.asIntN(8, 255n)`, big.NewInt(-1)},
		{`BigInt.asIntN(200, -1n)`, big.NewInt(-1)},
	} {
		res := mustOK(t, sandbox.Request{Source: `String(` + c.expr + `)`})
		if got := strings.Trim(string(res.Value), `"`); got != c.want.String() {
			t.Errorf("%s = %s, want %s", c.expr, got, c.want)
		}
	}
	_, err := run(t, sandbox.Request{Source: `BigInt.asUintN(2 ** 31, -1n)`})
	if se := wantKind(t, err, sandbox.KindScript); !strings.Contains(se.Message, "RangeError") {
		t.Fatalf("want a RangeError, got %q", se.Message)
	}
}

// Номер области видимости пишется в байткод 16 битами: больше 65535
// областей в функции — SyntaxError, а не усечённый номер.
func TestTooManyScopes(t *testing.T) {
	res := mustOK(t, sandbox.Request{Source: `try { eval("{;}".repeat(65000)); "ok" } catch (e) { String(e) }`})
	if string(res.Value) != `"ok"` {
		t.Fatalf("65000 scopes: %s", res.Value)
	}
	for _, src := range []string{
		`try { eval("{;}".repeat(70000)); "ok" } catch (e) { String(e) }`,
		`try { new Function("{;}".repeat(70000)); "ok" } catch (e) { String(e) }`,
	} {
		res := mustOK(t, sandbox.Request{Source: src})
		if string(res.Value) != `"SyntaxError: too many scopes"` {
			t.Fatalf("%s: %s", src, res.Value)
		}
	}
}

// Разбор и компиляция (скрипта, eval, Function, RegExp) опрашивают срок.
// До исправления эти случаи шли 1,3–6 с при сроке 50 мс; срок здесь 300 мс,
// чтобы входная строка успевала построиться и срок истекал в компиляции.
func TestDeadlineStopsCompilation(t *testing.T) {
	for _, src := range []string{
		`new Function("while(0);".repeat(5e6))`,
		`new Function("0?0:0;".repeat(5e6))`,
		`new Function("[" + "1,".repeat(2e7) + "]")`,
		`eval("[" + "1,".repeat(1e7) + "]")`,
		`new RegExp("a".repeat(9e7))`,
		`new RegExp("[a-z]".repeat(1.5e7))`,
		`for (;;) { try { eval("[" + "1,".repeat(1e6) + "]") } catch (e) {} }`,
		`for (;;) { try { new RegExp("[a-z]".repeat(1e6)) } catch (e) {} }`,
		// Не компиляция, но тоже шли больше секунды без опроса срока.
		`escape("a".repeat(9e7)).length`,
		`unescape("%41".repeat(3e7)).length`,
		`((1n << 1048000n) - 1n).toString().length`,
		`const x = (1n << 260000n) - 1n; let n = 0; for (let i = 0; i < 20; i++) n += x.toString(36).length; n`,
	} {
		t.Run(src, func(t *testing.T) {
			ctx := context.Background()
			req := sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: 300 * time.Millisecond, Memory: 112 << 20}}
			start := time.Now()
			err := runBounded(t, ctx, req, 3*time.Second)
			if d := time.Since(start); d > time.Second {
				t.Fatalf("run took %v with a 300ms limit", d)
			}
			var se *sandbox.Error
			if err != nil && !errors.As(err, &se) {
				t.Fatalf("engine failure: %v", err)
			}
		})
	}
}

// Сортировка типизированного массива без функции сравнения целиком на C:
// 1,3·10^7 чисел — около 2,5 с. Срок истекает во время сортировки и
// останавливает её (до исправления — после её конца).
func TestDeadlineStopsTypedArraySort(t *testing.T) {
	src := `const a = new Float64Array(1.3e7);
for (let i = 0; i < a.length; i++) a[i] = (i * 2654435761) % 1000003;
for (;;) { a.sort(); a.reverse() }`
	limit := 4500 * time.Millisecond
	start := time.Now()
	err := runBounded(t, context.Background(), sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: limit, Memory: 112 << 20}}, 20*time.Second)
	wantKind(t, err, sandbox.KindTimeout)
	if over := time.Since(start) - limit; over > time.Second {
		t.Fatalf("sort overshot the limit by %v", over)
	}
	res := mustOK(t, sandbox.Request{Source: `const a = new Float64Array([3, -1, 2.5, NaN, -0, 0]); a.sort(); Array.from(a).map(String).join()`})
	if string(res.Value) != `"-1,0,0,2.5,3,NaN"` {
		t.Fatalf("sort result %s", res.Value)
	}
}

// Отказ realloc формы объекта при росте свойств: QuickJS снимал форму со
// списка объектов сборщика, а исключение «out of memory» создавалось до
// возврата формы в список и могло запустить сборку мусора. Список портился,
// и освобождение рантайма в конце запуска зацикливалось — запуск не
// возвращался никогда. Предел памяти перебирается вокруг найденного
// значения: точная граница зависит от раскладки кучи.
func TestShapeReallocFailureDoesNotHang(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	src := `const o = {}; for (let i = 0; i < 2e6; i++) o["k" + i] = i; 1`
	for mem := uint64(9_050_000); mem < 9_150_000; mem += 4099 {
		done := make(chan error, 1)
		go func() {
			_, err := e.Run(context.Background(), sandbox.Request{Source: src, Limits: sandbox.Limits{Memory: mem}})
			done <- err
		}()
		select {
		case err := <-done:
			wantKind(t, err, sandbox.KindMemory)
		case <-time.After(10 * time.Second):
			t.Fatalf("run with Memory %d did not return", mem)
		}
	}
}

// Прерванная компиляция RegExp — не SyntaxError: скрипт не может поймать
// её и вернуть значение как ни в чём не бывало.
func TestInterruptedRegExpCompileIsNotCatchable(t *testing.T) {
	src := `const p = "[a-z]".repeat(1e7); try { new RegExp(p) } catch (e) { "caught: " + e.name }`
	err := runBounded(t, context.Background(), sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: 300 * time.Millisecond, Memory: 112 << 20}}, 5*time.Second)
	wantKind(t, err, sandbox.KindTimeout)
}
