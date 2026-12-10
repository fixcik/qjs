package sandbox_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// Встроенные функции, которые идут циклом по length без интерпретатора и
// почти без выделений памяти. Без опроса прерываний в доступе к свойствам
// они не останавливаются ни сроком, ни отменой контекста.
var nativeLoops = []string{
	`Array.prototype.indexOf.call({length: 2**53 - 1}, 1)`,
	`Array.prototype.includes.call({length: 1e9}, 1)`,
	`String.raw({raw: {length: 2**53 - 1}})`,
	`Array.prototype.join.call({length: 2**53 - 1})`,
	`Array(2**32 - 1).join("ab")`,
	`"ab".split("").concat(new Array(2**31 - 2))`,
	`Array(1e8).indexOf(1)`,
	`Array(1e8).sort()`,
	`Array(1e8).reverse()`,
	`Array(1e8).copyWithin(0, 1)`,
	`Array(1e8).every(() => true)`,
	`let a = []; for (let i = 0; i < 1e5; i++) a = [a]; JSON.stringify(a)`,
}

// runBounded запускает скрипт и ждёт итога не дольше bound: зависший
// запуск остаётся крутиться в горутине, тест падает с понятным сообщением.
func runBounded(t *testing.T, ctx context.Context, req sandbox.Request, bound time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := testEngine.Run(ctx, req)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(bound):
		t.Fatalf("run did not stop within %v", bound)
		return nil
	}
}

func TestDeadlineStopsNativeLoopsOverLength(t *testing.T) {
	for _, src := range nativeLoops {
		t.Run(src, func(t *testing.T) {
			err := runBounded(t, context.Background(), sandbox.Request{
				Source: src,
				Limits: sandbox.Limits{Timeout: 50 * time.Millisecond},
			}, 5*time.Second)
			var se *sandbox.Error
			if !errors.As(err, &se) {
				t.Fatalf("want *sandbox.Error, got %v", err)
			}
			// Глубокий JSON.stringify может упереться в стек раньше срока.
			if se.Kind != sandbox.KindTimeout && !(se.Kind == sandbox.KindStack && src[:3] == "let") {
				t.Fatalf("want timeout, got %s: %s", se.Kind, se.Message)
			}
		})
	}
}

func TestCancelStopsNativeLoopsOverLength(t *testing.T) {
	for _, src := range nativeLoops {
		t.Run(src, func(t *testing.T) {
			// Срок контекста много меньше времени, за которое String.raw
			// доходит до предела памяти (~0,1 с при 112 МиБ): иначе исход
			// решала бы гонка срока и предела.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			err := runBounded(t, ctx, sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Hour, Memory: 112 << 20}}, 5*time.Second)
			wantKind(t, err, sandbox.KindTimeout)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("want the context deadline as the cause, got %v", err)
			}
		})
	}
}
