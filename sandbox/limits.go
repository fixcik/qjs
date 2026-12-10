package sandbox

import (
	"fmt"
	"time"
)

// Limits — пределы одного запуска. Нулевое поле — значение по умолчанию.
type Limits struct {
	// Timeout — время исполнения JS без времени внутри Host.Call. Общий
	// предел по стене хост задаёт отменой контекста Run.
	Timeout time.Duration
	// Memory — предел памяти рантайма QuickJS в байтах, от MinMemory. Хост
	// задаёт его из своего конфига; базовый расход и пики на типичных
	// скриптах — docs/sandbox-results.md.
	Memory uint64
	// StackBytes — стек QuickJS; от MinStackBytes до MaxStackBytes.
	StackBytes uint32
	// MaxBridgeCalls — число вызовов tools.* за запуск.
	MaxBridgeCalls int
	// MaxBridgeArgBytes — размер JSON аргументов одного вызова.
	MaxBridgeArgBytes int
	// MaxBridgeResultBytes — размер JSON ответа одного вызова.
	MaxBridgeResultBytes int
	// MaxResultBytes — размер JSON результата скрипта.
	MaxResultBytes int
	// MaxLogBytes — суммарный размер строк console.log (каждая строка стоит
	// длину + 1 байт); лишнее отбрасывается. 0 — умолчание, отрицательное
	// значение (NoLog) — лог не копится вовсе.
	MaxLogBytes int
	// MaxSourceBytes — длина текста скрипта в байтах.
	MaxSourceBytes int
}

// MinMemory — нижняя граница Limits.Memory. Построенный контекст QuickJS
// занимает около 64 КиБ; предел ниже четырёх таких не оставляет места
// скрипту и проверен хуже: построение контекста идёт без предела, и запуск
// с пределом меньше базового расхода кончается отказом по памяти сразу
// после него.
const MinMemory = 256 << 10

// MinStackBytes — нижняя граница Limits.StackBytes. С меньшим стеком
// QuickJS не успевает построить даже объект RangeError переполнения.
const MinStackBytes = 64 << 10

// MaxStackBytes — верхняя граница Limits.StackBytes. Теневой стек C в
// qjs.wasm — 2 МиБ (WASM_STACK_SIZE в scripts/build-wasm.sh); запас нужен
// под кадры C, которые QuickJS не учитывает, и под сам обработчик ошибки.
const MaxStackBytes = 1536 << 10

// NoLog — значение Limits.MaxLogBytes, при котором console.log ничего не копит.
const NoLog = -1

// DefaultLimits — значения по умолчанию.
var DefaultLimits = Limits{
	Timeout:              time.Second,
	Memory:               64 << 20,
	StackBytes:           1 << 20,
	MaxBridgeCalls:       50,
	MaxBridgeArgBytes:    64 << 10,
	MaxBridgeResultBytes: 1 << 20,
	MaxResultBytes:       1 << 20,
	MaxLogBytes:          64 << 10,
	MaxSourceBytes:       1 << 20,
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits
	if l.Timeout > 0 {
		d.Timeout = l.Timeout
	}
	if l.Memory > 0 {
		d.Memory = l.Memory
	}
	if l.StackBytes > 0 {
		d.StackBytes = l.StackBytes
	}
	if l.MaxBridgeCalls > 0 {
		d.MaxBridgeCalls = l.MaxBridgeCalls
	}
	if l.MaxBridgeArgBytes > 0 {
		d.MaxBridgeArgBytes = l.MaxBridgeArgBytes
	}
	if l.MaxBridgeResultBytes > 0 {
		d.MaxBridgeResultBytes = l.MaxBridgeResultBytes
	}
	if l.MaxResultBytes > 0 {
		d.MaxResultBytes = l.MaxResultBytes
	}
	if l.MaxSourceBytes > 0 {
		d.MaxSourceBytes = l.MaxSourceBytes
	}
	if l.MaxLogBytes != 0 {
		d.MaxLogBytes = l.MaxLogBytes
	}
	return d
}

func (l Limits) validate(minMemory, maxMemory uint64) error {
	if l.StackBytes < MinStackBytes || l.StackBytes > MaxStackBytes {
		return fmt.Errorf("sandbox: StackBytes %d is outside [%d, %d]", l.StackBytes, MinStackBytes, MaxStackBytes)
	}
	if l.Memory < minMemory {
		return fmt.Errorf("sandbox: Memory %d is below %d", l.Memory, minMemory)
	}
	if l.Memory > maxMemory {
		return fmt.Errorf("sandbox: Memory %d exceeds engine limit %d", l.Memory, maxMemory)
	}
	return nil
}
