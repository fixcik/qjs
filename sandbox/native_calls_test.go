package sandbox_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// Вопрос хосту о сроке дороже самой короткой встроенной функции. Пока куча
// мала, ни один вызов не займёт заметного времени, и вопросы идут раз в
// несколько вызовов.
func TestNativeCallsOnSmallHeapShareDeadlinePolls(t *testing.T) {
	mustOK(t, sandbox.Request{Source: `let n = 0; for (let i = 0; i < 1e4; i++) n += Math.abs(-i); n`})
	if polls := sandbox.LastPolls(testEngine); polls > 1000 || polls < 50 {
		t.Fatalf("got %d polls for 10000 native calls, want one per several calls", polls)
	}
}

// На большой куче один вызов идёт доли секунды (проход по массиву), и срок
// проверяется перед каждым.
func TestNativeCallsOnLargeHeapPollEveryTime(t *testing.T) {
	mustOK(t, sandbox.Request{
		Source: `const a = new Uint8Array(8 << 20); let n = 0; for (let i = 0; i < 300; i++) n += a.at(i); n`,
	})
	if polls := sandbox.LastPolls(testEngine); polls < 300 {
		t.Fatalf("got %d polls for 300 native calls over an 8 MiB heap, want one per call", polls)
	}
}

// После отказа по памяти, даже перехваченного, скрипт не вызовет ни одного
// тула: ни после отказа внутри встроенной функции, ни после отказа в байткоде.
func TestNoHostCallsAfterCaughtOutOfMemory(t *testing.T) {
	for name, src := range map[string]string{
		"in a native function": `try { "x".repeat(8 << 20) } catch {} tools.echo(1)`,
		"in bytecode":          `let a = null; try { for (;;) a = {a, b: 1, c: 2} } catch {} a = null; tools.echo(1)`,
		// Отказ, пойманный внутри сериализации аргумента самого вызова.
		"in toJSON of the argument":       `tools.echo({toJSON() { try { "x".repeat(8 << 20) } catch {} return 1 }})`,
		"in a getter of the argument":     `tools.echo({get a() { try { "x".repeat(8 << 20) } catch {} return 1 }})`,
		"in a proxy trap of the argument": `tools.echo(new Proxy({}, {ownKeys() { try { "x".repeat(8 << 20) } catch {} return [] }}))`,
		"in toJSON, the call is in a try": `try { tools.echo({toJSON() { try { "x".repeat(8 << 20) } catch {} return 1 }}) } catch {} tools.echo(2)`,
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			_, err := run(t, sandbox.Request{
				Source: src,
				Tools:  []string{"echo"},
				Host: sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
					calls++
					return json.RawMessage(`1`), nil
				}),
				Limits: sandbox.Limits{Memory: 4 << 20, Timeout: time.Minute},
			})
			wantKind(t, err, sandbox.KindMemory)
			if calls != 0 {
				t.Fatalf("the host was called %d times after the memory limit was hit", calls)
			}
		})
	}
}

// colliding — свойства, чьи ключи попадают в одну цепочку хеша: поиск каждого
// проходит в среднем половину остальных, и вызов на куче в сотни килобайт
// делает миллионы шагов.
const collidingKeys = 4000
const colliding = `const o = {}; for (let i = 0; i < 4000; i++) o[i * 65536] = 1;`

// Размер кучи не говорит о цене таких вызовов, поэтому шаги по цепочке
// считаются сами: не больше 2^18 между вопросами хосту.
func TestPropertyChainsPollByLength(t *testing.T) {
	const calls = 10
	for name, c := range map[string]struct{ setup, op string }{
		"isFrozen":                  {`Object.freeze(o);`, `Object.isFrozen(o)`},
		"isSealed":                  {`Object.seal(o);`, `Object.isSealed(o)`},
		"freeze":                    {``, `Object.freeze(o)`},
		"seal":                      {``, `Object.seal(o)`},
		"values":                    {``, `Object.values(o)`},
		"keys":                      {``, `Object.keys(o)`},
		"entries":                   {``, `Object.entries(o)`},
		"assign":                    {``, `Object.assign({}, o)`},
		"getOwnPropertyDescriptors": {``, `Object.getOwnPropertyDescriptors(o)`},
		"defineProperties":          {`for (const k in o) o[k] = {value: 1, configurable: true};`, `Object.defineProperties({}, o)`},
		"JSON.stringify":            {``, `JSON.stringify(o)`},
		"bytecode get":              {``, `for (let i = 0; i < 4000; i++) o[i * 65536]`},
		"bytecode in":               {``, `for (let i = 0; i < 4000; i++) (i * 65536) in o`},
	} {
		t.Run(name, func(t *testing.T) {
			mustOK(t, sandbox.Request{Source: colliding + c.setup})
			setup := sandbox.LastPolls(testEngine)
			mustOK(t, sandbox.Request{Source: colliding + c.setup + `for (let n = 0; n < 10; n++) { ` + c.op + ` } 1`})
			got := sandbox.LastPolls(testEngine) - setup
			want := uint64(calls * collidingKeys / 2 * collidingKeys >> 18)
			if got < want {
				t.Fatalf("got %d polls for %d calls, want at least %d", got, calls, want)
			}
		})
	}
}

// Исключение из ловушки isExtensible после обхода свойств теряло их список.
func TestIsSealedFailureFreesProperties(t *testing.T) {
	for _, fn := range []string{"isSealed", "isFrozen"} {
		mustOK(t, sandbox.Request{Source: `
			const p = new Proxy(Object.freeze({a: 1, b: 2}), {isExtensible() { throw 1 }});
			try { Object.` + fn + `(p) } catch {} 1`})
		if n := sandbox.LastLeakedBytes(testEngine); n != 0 {
			t.Errorf("%s leaked %d bytes", fn, n)
		}
	}
}
