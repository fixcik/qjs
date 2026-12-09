package sandbox_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// Долгие строковые и BigInt-операции внутри одного вызова на C. Скрипт
// строит большой вход заранее (до срока), операция начинается почти у срока.
var stringLoops = []string{
	`const s = "a".repeat(5e7); s.replaceAll("a", "bb").length`,
	`const s = "a".repeat(5e7); s.replaceAll("a", "").length`,
	`const s = "a".repeat(5e7); s.replaceAll("a", "$&").length`,
	`const s = "a".repeat(3e7); s.replaceAll("", "-").length`,
	`const s = "a".repeat(1e7); s.replaceAll("a".repeat(1000) + "b", "").length`,
	`const s = "a".repeat(5e7); s.replace(/a/g, "bb").length`,
	`const s = "a".repeat(1e7); s.replace(/a/g, () => "b").length`,
	`const s = "a".repeat(1e7); s.split("a".repeat(1000) + "b").length`,
	`const s = "a".repeat(2e7); s.split("a").length`,
	`const s = "ab".repeat(1e7); s.split("").length`,
	`const s = "a".repeat(1e7); s.indexOf("a".repeat(1000) + "b")`,
	`const s = "a".repeat(1e7); s.lastIndexOf("a".repeat(1000) + "b")`,
	`const s = "a".repeat(1e7); s.includes("a".repeat(1000) + "b")`,
	`const s = "a".repeat(3e7); String.raw({raw: [s, s, s]}, s, s).length`,
	`const s = "a".repeat(3e7); s.concat(s, s).length`,
	`"a".padStart(1e8, "bc").length`,
	`const s = "\u00e9".repeat(1e7); s.normalize("NFD").length`,
	`const s = "a".repeat(5e7); s.toUpperCase().length`,
	`const s = "\u0130".repeat(1e7); s.toLowerCase().length`,
	`const s = "a".repeat(2e7); s.localeCompare(s + "b")`,
	`const s = " ".repeat(5e7) + "x"; s.trim().length`,
	`const s = "\u2028".repeat(1e7); JSON.stringify(s).length`,
	`(7n ** (2n ** 21n)).toString().length`,
}

// Срок прерывает каждую операцию. Срок 400 мс покрывает построение входа
// (десятки миллисекунд); поиск длинной подстроки и replaceAll без опроса шли
// бы от 1,4 до 12 с, верхняя граница — 3 с.
func TestDeadlineStopsLongStringOperations(t *testing.T) {
	for _, src := range stringLoops {
		t.Run(src, func(t *testing.T) {
			err := runBounded(t, context.Background(), sandbox.Request{
				Source: src,
				Limits: sandbox.Limits{Timeout: 400 * time.Millisecond, Memory: 112 << 20},
			}, 3*time.Second)
			// Итог может быть любым (часть операций упирается в память или
			// успевает до срока), важна граница по времени и отсутствие сбоя движка.
			var se *sandbox.Error
			if err != nil && !errors.As(err, &se) {
				t.Fatalf("engine failure: %v", err)
			}
		})
	}
}

// Заполнение буфера мелкими кусками (padStart, repeat) без выделений между
// ростами: при большом пределе памяти без опроса шло бы секунды после срока.
func TestDeadlineStopsLargeBufferFills(t *testing.T) {
	e, err := sandbox.NewEngine(context.Background(), sandbox.Options{PoolSize: 1, MaxMemoryBytes: 512 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	for _, src := range []string{
		`"a".padStart(4.5e8, "bc").length`,
		`"a".padEnd(4.5e8).length`,
		`"ab".repeat(2.25e8).length`,
		`"x".repeat(4.5e8).length`,
	} {
		t.Run(src, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				_, err := e.Run(context.Background(), sandbox.Request{
					Source: src,
					Limits: sandbox.Limits{Timeout: 50 * time.Millisecond, Memory: 496 << 20},
				})
				done <- err
			}()
			select {
			case err := <-done:
				wantKind(t, err, sandbox.KindTimeout)
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("run did not stop within 1.5s")
			}
		})
	}
}

func TestCancelStopsLongStringOperations(t *testing.T) {
	for _, src := range stringLoops[:4] {
		t.Run(src, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
			defer cancel()
			err := runBounded(t, ctx, sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: time.Hour, Memory: 112 << 20}}, 3*time.Second)
			var se *sandbox.Error
			if err != nil && !errors.As(err, &se) {
				t.Fatalf("engine failure: %v", err)
			}
		})
	}
}
