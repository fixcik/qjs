package sandbox_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// Размеры, у которых произведение «число элементов × размер элемента»
// переполняет 32-битный size_t в wasm32. Движок обязан отказать (memory или
// исключение скрипта), а не выделить маленький буфер и писать за его конец.
var sizeOverflowScripts = []string{
	`const a = []; a.length = 2**29 + 1; a.toReversed()`,
	`Array.prototype.toSorted.call({length: 2**29 + 1})`,
	`Array.prototype.with.call({length: 2**29 + 1}, 0, 1)`,
	`Array.prototype.toSpliced.call({length: 2**29 + 1}, 0, 0)`,
	`const o = {length: 2**29 + 1}; for (let i = 0; i < 1000; i++) o[i] = i; Array.prototype.toReversed.call(o)`,
	`const o = {length: 2**29 + 1}; for (let i = 0; i < 1000; i++) o[i] = i; Array.prototype.toSorted.call(o)`,
	`const a = []; a.length = 2**31 + 5; a.toReversed()`,
	`Array.prototype.toSorted.call({length: 2**31 + 5})`,
	`Object.keys(new Proxy({}, {ownKeys() { return {length: 2**29 + 1} }}))`,
	`Reflect.ownKeys(new Proxy({}, {ownKeys() { const k = {length: 2**29 + 1}; for (let i = 0; i < 1000; i++) k[i] = "k" + i; return k }}))`,
}

func TestSizeOverflowIsRefused(t *testing.T) {
	for _, src := range sizeOverflowScripts {
		t.Run(src, func(t *testing.T) {
			err := runBounded(t, context.Background(), sandbox.Request{Source: src, Limits: sandbox.Limits{Timeout: 2 * time.Second}}, 10*time.Second)
			var se *sandbox.Error
			if !errors.As(err, &se) {
				t.Fatalf("want *sandbox.Error, got an engine failure: %v", err)
			}
			if se.Kind != sandbox.KindMemory {
				t.Fatalf("want kind memory, got %v", err)
			}
			// Экземпляр из пула продолжает работать верно.
			res := mustOK(t, sandbox.Request{Source: `[3, 1, 2].toSorted().join()`})
			if string(res.Value) != `"1,2,3"` {
				t.Fatalf("next run is broken: %s", res.Value)
			}
		})
	}
}
