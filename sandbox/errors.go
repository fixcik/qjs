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
	// KindMemory — превышен Limits.Memory.
	KindMemory ErrorKind = "memory"
	// KindStack — превышен Limits.StackBytes и скрипт не перехватил RangeError.
	KindStack ErrorKind = "stack"
	// KindBridgeLimit — превышено число вызовов моста или размер аргументов
	// либо ответа тула.
	KindBridgeLimit ErrorKind = "bridge_limit"
	// KindOutputLimit — результат больше Limits.MaxResultBytes.
	KindOutputLimit ErrorKind = "output_limit"
	// KindHostAbort — Host.Call вернул ошибку, обёрнутую Abort: скрипт не
	// может её перехватить, запуск прерван.
	KindHostAbort ErrorKind = "host_abort"
)

// Abort оборачивает ошибку Host.Call, после которой скрипт продолжать не
// должен (обрыв). Обычная ошибка — исключение JS, которое скрипт может
// перехватить; ошибка из Abort прерывает исполнение, и Run возвращает
// *Error с KindHostAbort, причина доступна через errors.Is/As.
func Abort(err error) error {
	return &abortError{err: err}
}

type abortError struct{ err error }

func (a *abortError) Error() string { return a.err.Error() }
func (a *abortError) Unwrap() error { return a.err }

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
