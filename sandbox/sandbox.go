// Package sandbox исполняет короткие недоверенные JS-скрипты в QuickJS-ng,
// скомпилированном в WebAssembly и запущенном на wazero (чистый Go, без CGO).
//
// У скрипта нет файлов, сети, таймеров, модулей и настоящих часов. Наружу он
// может обратиться только через мост tools.<имя>(args), который обслуживает
// Host. Время, память, стек, число вызовов моста и размер вывода ограничены.
package sandbox

import (
	"context"
	"encoding/json"
	"time"
)

// Request — один запуск скрипта.
type Request struct {
	// Source — текст скрипта. Результат — значение последнего выражения
	// (как у eval); промис дожидается, если он разрешается без таймеров.
	Source string
	// AsFunction — исполнять Source как тело асинхронной функции: return на
	// верхнем уровне задаёт результат, await работает на верхнем уровне.
	// Номера строк в стеке и в синтаксических ошибках те же, что в Source.
	AsFunction bool
	// Input — JSON, доступный скрипту как глобальная переменная input.
	// Пустое значение — null.
	Input json.RawMessage
	// Tools — имена тулов, доступных скрипту как tools.<имя>(args).
	Tools []string
	// Host обслуживает вызовы тулов. Может быть nil, если Tools пуст.
	Host Host
	// Now — значение часов скрипта: Date.now() и new Date() без аргументов
	// возвращают именно его. Нулевое значение — начало эпохи Unix. Допустимый
	// диапазон — от 1970 года до 2262-го (наносекунды WASI без знака).
	Now time.Time
	// Seed — зерно Math.random. Одинаковое зерно даёт одинаковую
	// последовательность.
	Seed uint64
	// Limits — пределы запуска; нулевые поля заменяются значениями по умолчанию.
	Limits Limits
	// Profile — снять профиль времени JS в Result.Profile. Только для
	// разработки: запуск идёт на своём экземпляре, рядом работает горутина,
	// шлющая такты, и нужен GOMAXPROCS не меньше 2. Исход и вывод скрипта от
	// профиля не зависят, но срок Limits.Timeout расходуется немного быстрее.
	Profile bool

	interruptAt uint64 // для тестов: срок истекает на этом опросе хоста
}

// Host — мост к хосту. Call вызывается синхронно из скрипта; args и
// возвращаемое значение — JSON. Три исхода: результат; *ToolError —
// перехватываемое исключение JS с полями message и code; любая другая
// ошибка — обрыв без права перехвата, Run вернёт KindHostAbort. ctx — контекст
// вызывающего Run: Call должен вернуться при его отмене. Время внутри Call
// не входит в Limits.Timeout, свой срок у тула задаёт хост.
type Host interface {
	Call(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)
}

// HostFunc позволяет передать функцию как Host.
type HostFunc func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)

// Call вызывает f.
func (f HostFunc) Call(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	return f(ctx, name, args)
}

// Result — итог запуска.
type Result struct {
	// Value — JSON результата (JSON.stringify значения скрипта; undefined — null).
	// Пусто, если запуск завершился ошибкой.
	Value json.RawMessage
	// Logs — строки console.log в порядке вызова, не больше Limits.MaxLogBytes в сумме.
	Logs []string
	// LogsTruncated — часть вывода console.log отброшена по пределу.
	LogsTruncated bool
	Usage         Usage
	// Profile — профиль запуска с Request.Profile, в том числе неудачного;
	// иначе nil.
	Profile *Profile
	// Error — ошибка скрипта или превышение предела; тот же указатель
	// возвращает Run вторым значением.
	Error *Error
}

// Usage — расход ресурсов запуска.
type Usage struct {
	// Duration — время запуска по стене, вместе с вызовами моста.
	Duration time.Duration
	// JSDuration — время исполнения JS (Duration - BridgeDuration); именно
	// его ограничивает Limits.Timeout.
	JSDuration time.Duration
	// BridgeDuration — время внутри Host.Call.
	BridgeDuration time.Duration
	// PeakMemoryBytes — пик памяти рантайма QuickJS (без теневого стека и
	// служебной памяти модуля wasm).
	PeakMemoryBytes uint64
	BridgeCalls     int
}
