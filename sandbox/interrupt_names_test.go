package sandbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// runOrHang возвращает ошибку запуска; зависший запуск роняет тест, а не
// держит его до общего срока.
func runOrHang(t *testing.T, e *sandbox.Engine, req sandbox.Request, at uint64) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := e.Run(context.Background(), req)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("run hung, interrupted at poll %d (0 is the full run)", at)
		return nil
	}
}

// Объявление глобальных имён отдаёт их по одному; прерывание посреди списка
// оставляло отданные в списке, и снос функции освобождал их второй раз.
// Имён больше 10 000: иначе опрос срока внутри списка не срабатывает.
// Место отказа — в последних опросах запуска, их и перебираем; после объявления
// функций опросов больше: их ещё создают.
func TestInterruptWhileDeclaringGlobalNames(t *testing.T) {
	const names = `const v = Array.from({length: 12000}, (_, i) => "name" + i);`
	for _, tc := range []struct {
		name, src string
		tail      uint64 // сколько последних опросов перебрать
	}{
		{"var", names + `(0, eval)("var " + v.join())`, 30},
		{"var with values", names + `(0, eval)("var " + v.map(x => x + "=1").join())`, 30},
		{"function", names + `(0, eval)(v.map(x => "function " + x + "(){}").join(";"))`, 200},
		{"let and var", names + `(0, eval)("let " + v.slice(0, 50).join() + "; var " + v.slice(50).join())`, 30},
		{"direct eval", names + `(function () { let a, b, c; eval("var " + v.join()) })()`, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t, sandbox.Options{})
			req := sandbox.Request{Source: tc.src + "; 1", Limits: sandbox.Limits{Timeout: time.Minute}}
			if err := runOrHang(t, e, req, 0); err != nil {
				t.Fatal(err)
			}
			polls := sandbox.LastPolls(e)
			for n := polls - min(polls, tc.tail) + 1; n <= polls; n++ {
				wantKind(t, runOrHang(t, e, sandbox.WithInterruptAt(req, n), n), sandbox.KindTimeout)
				if leaked := sandbox.LastLeakedBytes(e); leaked != 0 {
					t.Fatalf("%d bytes leaked after an interrupt at poll %d of %d", leaked, n, polls)
				}
			}
		})
	}
}
