package sandbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// selfHandled — Proxy, у которого обработчик сам такой же Proxy: поиск ловушки
// на каждом уровне вдвое умножает работу, 40 уровней — 2^40 обращений.
const selfHandled = `let p = function() {}; for (let i = 0; i < 40; i++) p = new Proxy(p, p);`

// Вложенные Proxy разбирает код на C: пока он сам не спрашивал хост, ни срок,
// ни отмена не действовали, и Run не возвращался.
var nestedProxies = map[string]string{
	"get":                      selfHandled + `p.x`,
	"set":                      selfHandled + `p.x = 1`,
	"has":                      selfHandled + `"x" in p`,
	"delete":                   selfHandled + `delete p.x`,
	"apply":                    selfHandled + `p()`,
	"construct":                selfHandled + `new p`,
	"ownKeys":                  selfHandled + `Reflect.ownKeys(p)`,
	"getOwnPropertyDescriptor": selfHandled + `Object.getOwnPropertyDescriptor(p, "x")`,
	"defineProperty":           selfHandled + `Object.defineProperty(p, "x", {value: 1})`,
	"getPrototypeOf":           selfHandled + `Object.getPrototypeOf(p)`,
	"setPrototypeOf":           selfHandled + `Object.setPrototypeOf(p, null)`,
	"isExtensible":             selfHandled + `Object.isExtensible(p)`,
	"preventExtensions":        selfHandled + `Object.preventExtensions(p)`,
	"instanceof":               selfHandled + `({}) instanceof p`,
	"prototype chain":          selfHandled + `Object.create(p).x`,
	"caught":                   selfHandled + `for (;;) try { p.x } catch {}`,
	"JSON.stringify":           selfHandled + `JSON.stringify([p, new Proxy({}, p)])`,
	"result":                   selfHandled + `new Proxy({}, p)`,
	// Array.isArray идёт по целям без ловушек: шаг дёшев, но цепочка длинная,
	// а flat проходит её для каждого элемента.
	"isArray in flat": `let p = {}; for (let i = 0; i < 2e5; i++) p = new Proxy(p, {}); Array(1e6).fill(p).flat()`,
}

func TestDeadlineStopsNestedProxies(t *testing.T) {
	for name, src := range nestedProxies {
		t.Run(name, func(t *testing.T) {
			err := runBounded(t, context.Background(), sandbox.Request{
				Source: src, Limits: sandbox.Limits{Timeout: 100 * time.Millisecond, Memory: 112 << 20},
			}, 10*time.Second)
			wantKind(t, err, sandbox.KindTimeout)
		})
	}
}

func TestCancelStopsNestedProxies(t *testing.T) {
	for _, name := range []string{"get", "ownKeys", "caught"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			err := runBounded(t, ctx, sandbox.Request{
				Source: nestedProxies[name], Limits: sandbox.Limits{Timeout: time.Hour},
			}, 10*time.Second)
			wantKind(t, err, sandbox.KindTimeout)
		})
	}
}

// Связанные функции и instanceof тоже рекурсивны, но каждый уровень — один
// переход: цепочка обязана закончиться ответом или штатной ошибкой.
func TestLongBoundChainsEndNormally(t *testing.T) {
	const chain = `let f = function() {}; for (let i = 0; i < 1e5; i++) {
		f = f.bind(); Object.defineProperty(f, Symbol.hasInstance, {value: HAS}); Object.defineProperty(f, "name", {value: ""}) }`
	for name, src := range map[string]string{
		"call":                  `try { f() } catch (e) { e.name }; 1`,
		"construct":             `try { new f } catch (e) { e.name }; 1`,
		"instanceof":            `try { ({}) instanceof f } catch (e) { e.name }; 1`,
		"realm of a new.target": `try { Reflect.construct(Object, [], f) } catch (e) { e.name }; 1`,
	} {
		for _, has := range []string{"undefined", "Function.prototype[Symbol.hasInstance]"} {
			t.Run(name+"/"+has, func(t *testing.T) {
				err := runBounded(t, context.Background(), sandbox.Request{
					Source: "const HAS = " + has + ";" + chain + src,
					Limits: sandbox.Limits{Timeout: 30 * time.Second, Memory: 112 << 20},
				}, 40*time.Second)
				if err != nil {
					t.Fatalf("got %v, want a normal result", err)
				}
			})
		}
	}
}
