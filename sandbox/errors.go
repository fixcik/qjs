package sandbox

import (
	"errors"
	"fmt"
)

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
	// KindHostAbort — Host.Call вернул ошибку, отличную от *ToolError: скрипт
	// не может её перехватить, запуск прерван, причина — в Unwrap.
	KindHostAbort ErrorKind = "host_abort"
	// KindSourceLimit — текст скрипта длиннее Limits.MaxSourceBytes.
	KindSourceLimit ErrorKind = "source_limit"
)

// ErrScriptTimeout — причина KindTimeout, когда исчерпан Limits.Timeout
// (время исполнения JS). Отмена или дедлайн контекста Run дают причину
// context.Cause(ctx), и errors.Is отличает одно от другого.
var ErrScriptTimeout = errors.New("sandbox: JS execution time limit exceeded")

// ToolError — ошибка тула, которую скрипт видит как перехватываемое
// исключение: Error с перечисляемыми свойствами message, code и Fields.
// Любая другая ошибка Host.Call (в том числе ctx.Err()) — обрыв: скрипт её
// перехватить не может.
type ToolError struct {
	Code    string
	Message string
	// Fields — дополнительные строковые свойства исключения, в порядке
	// ключей. Ключи message, code, name, stack, __proto__ и constructor
	// движок пропускает: поле не подменяет стандартные свойства Error.
	// Вид ключа, ключи из цепочки прототипов и пределы полей —
	// docs/sandbox-spec.md, «Мост».
	Fields map[string]string
}

func (e *ToolError) Error() string {
	if e == nil {
		return "sandbox: nil *ToolError"
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

// Abort явно помечает ошибку Host.Call как обрыв. Обрывом и так считается
// любая ошибка, кроме *ToolError; Abort оставлен для ясности в коде хоста и
// на случай, если хост оборачивает *ToolError, но хочет оборвать запуск.
func Abort(err error) error {
	return &abortError{err: err}
}

type abortError struct{ err error }

func (a *abortError) Error() string {
	if a.err == nil {
		return errAbortWithoutCause.Error()
	}
	return a.err.Error()
}

// errAbortWithoutCause — причина обрыва, если хост вернул Abort(nil) или
// *ToolError, равный nil.
var errAbortWithoutCause = errors.New("sandbox: host aborted the run without a cause")

// HostPanicError — причина KindHostAbort, если Host.Call запаниковал. Текст
// ошибки — только значение паники; Go-стек хоста — в поле Stack.
type HostPanicError struct {
	Value any
	Stack []byte
}

func (e *HostPanicError) Error() string { return fmt.Sprintf("host panicked: %v", e.Value) }
func (a *abortError) Unwrap() error     { return a.err }

// Error — ошибка скрипта или превышение предела.
type Error struct {
	Kind    ErrorKind
	Message string
	// Stack — стек вызовов JS, если он есть у исключения.
	Stack string
	// Trapped — исход определён по флагам после ловушки wasm, а не по
	// штатному возврату движка: в C остался недосмотренный путь отказа.
	// Экземпляр уже закрыт; хосту стоит считать такие исходы отдельно.
	Trapped bool
	cause   error
}

func (e *Error) Error() string {
	return "sandbox: " + string(e.Kind) + ": " + e.Message
}

// Unwrap отдаёт причину: для KindTimeout — ErrScriptTimeout или
// context.Cause контекста Run, для KindHostAbort — ошибку хоста.
func (e *Error) Unwrap() error { return e.cause }
