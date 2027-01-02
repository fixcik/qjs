package sandbox_test

import (
	"context"
	"testing"

	"github.com/fixcik/qjs/sandbox"
)

// Учёт памяти читает размер блока из заголовка dlmalloc. Другая libc в сборке
// молча сломала бы предел памяти, поэтому числа сверяются с её функцией.
func TestUsableSizeMatchesLibc(t *testing.T) {
	var sizes [][2]uint32
	for n := uint32(1); n <= 2048; n++ {
		sizes = append(sizes, [2]uint32{n, n + n/2 + 1})
	}
	for n := uint32(4096); n <= 32<<20; n *= 2 {
		sizes = append(sizes, [2]uint32{n - 1, n + 1}, [2]uint32{n + 1, n / 3})
	}
	bad, err := sandbox.CheckUsableSize(context.Background(), testEngine, sizes)
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) != 0 {
		t.Fatalf("the block header disagrees with malloc_usable_size for %d sizes, first %v", len(bad), bad[0])
	}
}
