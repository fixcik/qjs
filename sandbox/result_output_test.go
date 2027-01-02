package sandbox_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fixcik/qjs/sandbox"
)

// Тексты результата: ASCII отдаётся хосту без копии, Latin-1 и широкие строки
// перекодируются в UTF-8 в новом выделении, а оно может не удаться.
var resultOutputs = []struct {
	name, source string
	function     bool
}{
	{"ascii", `Array(3000).fill("abc".repeat(30))`, false},
	{"latin1", `Array(3000).fill("é".repeat(90))`, false},
	{"wide", `Array(3000).fill("абв".repeat(30))`, false},
	{"wide above the poll step of the allocator", `"я".repeat(1.5e6)`, false},
	{"surrogates", `Array(3000).fill("😀\ud83d".repeat(30))`, false},
	{"promise", `return Array(3000).fill("абв".repeat(30))`, true},
}

// Срок, который вышел при выдаче готового результата, — срок, а не успех с
// пустым значением. Перебираются все опросы хоста с конца.
func TestDeadlineDuringResultOutput(t *testing.T) {
	for _, tc := range resultOutputs {
		t.Run(tc.name, func(t *testing.T) {
			req := sandbox.Request{Source: tc.source, AsFunction: tc.function, Limits: sandbox.Limits{Timeout: time.Minute, MaxResultBytes: 8 << 20}}
			mustOK(t, req)
			polls := sandbox.LastPolls(testEngine)
			for n := polls; n > 0 && n+60 > polls; n-- {
				res, err := run(t, sandbox.WithInterruptAt(req, n))
				if err == nil {
					t.Fatalf("interrupt at poll %d of %d was lost, the value has %d bytes", n, polls, len(res.Value))
				}
				wantKind(t, err, sandbox.KindTimeout)
				if leaked := sandbox.LastLeakedBytes(testEngine); leaked != 0 {
					t.Fatalf("interrupt at poll %d of %d leaked %d bytes", n, polls, leaked)
				}
			}
		})
	}
}

// Память, которой не хватило на текст результата, — отказ по памяти.
func TestMemoryLimitDuringResultOutput(t *testing.T) {
	for _, tc := range resultOutputs {
		t.Run(tc.name, func(t *testing.T) {
			req := sandbox.Request{Source: tc.source, AsFunction: tc.function, Limits: sandbox.Limits{Timeout: time.Minute, MaxResultBytes: 8 << 20}}
			full := mustOK(t, req)
			failed := 0
			for i := uint64(1); i <= 60; i++ {
				req.Limits.Memory = full.Usage.PeakMemoryBytes - i*full.Usage.PeakMemoryBytes/120
				if req.Limits.Memory < sandbox.MinMemory {
					break
				}
				res, err := run(t, req)
				if leaked := sandbox.LastLeakedBytes(testEngine); leaked != 0 {
					t.Fatalf("limit %d leaked %d bytes", req.Limits.Memory, leaked)
				}
				if err == nil {
					if string(res.Value) != string(full.Value) {
						t.Fatalf("limit %d of %d: success with %d bytes of %d", req.Limits.Memory, full.Usage.PeakMemoryBytes, len(res.Value), len(full.Value))
					}
					continue
				}
				failed++
				wantKind(t, err, sandbox.KindMemory)
			}
			if failed == 0 {
				t.Fatal("no limit was too small, the sweep proves nothing")
			}
		})
	}
}

// Текст ошибки и строка журнала идут тем же путём: потерянный из-за срока
// текст не выдаётся за ошибку скрипта.
func TestDeadlineDuringErrorAndLogOutput(t *testing.T) {
	text, _ := json.Marshal(strings.Repeat("абв", 3000))
	for _, source := range []string{
		`throw new Error(` + string(text) + `)`,
		`throw ` + string(text),
		`console.log(` + string(text) + `); 1`,
	} {
		_, _ = run(t, sandbox.Request{Source: source})
		polls := sandbox.LastPolls(testEngine)
		for n := polls; n > 0 && n+60 > polls; n-- {
			_, err := run(t, sandbox.WithInterruptAt(sandbox.Request{Source: source}, n))
			wantKind(t, err, sandbox.KindTimeout)
			if leaked := sandbox.LastLeakedBytes(testEngine); leaked != 0 {
				t.Fatalf("%.30s: interrupt at poll %d of %d leaked %d bytes", source, n, polls, leaked)
			}
		}
	}
}
