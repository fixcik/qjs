package sandbox

// ErrorKind различает причины, по которым скрипт не дал результата.
type ErrorKind string

const (
	// KindSyntax — скрипт не разобрался.
	KindSyntax ErrorKind = "syntax"
	// KindScript — необработанное исключение скрипта (в том числе
	// отклонённый промис и непредставимый в JSON результат).
	KindScript ErrorKind = "script"
	// KindTimeout — истёк Limits.Timeout или отменён контекст вызова.
	KindTimeout ErrorKind = "timeout"
	// KindMemory — превышен Limits.MemoryBytes.
	KindMemory ErrorKind = "memory"
	// KindStack — превышен Limits.StackBytes и скрипт не перехватил RangeError.
	KindStack ErrorKind = "stack"
	// KindBridgeLimit — превышено число вызовов моста или размер аргументов
	// либо ответа тула.
	KindBridgeLimit ErrorKind = "bridge_limit"
	// KindOutputLimit — результат больше Limits.MaxResultBytes.
	KindOutputLimit ErrorKind = "output_limit"
)

// Error — ошибка скрипта или превышение предела.
type Error struct {
	Kind    ErrorKind
	Message string
	// Stack — стек вызовов JS, если он есть у исключения.
	Stack string
	cause error
}

func (e *Error) Error() string {
	return "sandbox: " + string(e.Kind) + ": " + e.Message
}

// Unwrap отдаёт причину: для KindTimeout по отмене контекста —
// context.Canceled или context.DeadlineExceeded.
func (e *Error) Unwrap() error { return e.cause }
