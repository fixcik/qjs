# sandbox

Исполнитель коротких недоверенных JS-скриптов для хост-приложения на Go: QuickJS-ng в WebAssembly на
wazero, без CGO. У скрипта нет файлов, сети, таймеров, модулей и настоящих часов; наружу — только мост
`tools.<имя>(args)`. Время JS, память, стек, вызовы моста и вывод ограничены.

Спецификация — [`docs/sandbox-spec.md`](../docs/sandbox-spec.md), замеры —
[`docs/sandbox-results.md`](../docs/sandbox-results.md).

## Использование

```go
engine, err := sandbox.NewEngine(ctx, sandbox.Options{}) // раз на процесс: компиляция ~0,2 с
if err != nil { ... }

res, err := engine.Run(ctx, sandbox.Request{
	Source: `const r = tools.search({q: input.q}); r.items.length`,
	Input:  json.RawMessage(`{"q":"x"}`),
	Tools:  []string{"search"},
	Host: sandbox.HostFunc(func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		res, err := callTool(ctx, name, args)
		if errors.Is(err, errNotFound) {
			// Перехватываемое исключение JS: e.message и e.code.
			return nil, &sandbox.ToolError{Code: "not_found", Message: "nothing found"}
		}
		return res, err // любая другая ошибка — обрыв: скрипт его не перехватит
	}),
	Now:    time.Now(), // Date.now() скрипта
	Seed:   42,         // зерно Math.random
	Limits: sandbox.Limits{Timeout: time.Second, Memory: 64 << 20},
})
var se *sandbox.Error
if errors.As(err, &se) {
	// se.Kind: syntax, script, timeout, memory, stack, bridge_limit, output_limit, host_abort,
	// source_limit
}
_ = res.Value // JSON результата: значение последнего выражения скрипта
_ = res.Logs  // console.log
_ = res.Usage // JSDuration, BridgeDuration, PeakMemoryBytes, BridgeCalls
```

`sandbox.Run(ctx, req)` — то же на движке по умолчанию.

### Исходы `Host.Call`

| Хост вернул | Скрипт видит | `Run` |
|---|---|---|
| JSON | разобранное значение | — |
| `*sandbox.ToolError` | перехватываемое `Error` с перечисляемыми `message`, `code` и строковыми полями из `Fields` (тексты до 16 КиБ; полей до 16, ключ — идентификатор до 64 байт, на поля 32 КиБ, лишнее пропускается) | — |
| любую другую ошибку, в том числе `ctx.Err()` и `sandbox.Abort(err)` | ничего: исполнение обрывается | `*Error` с `KindHostAbort`, исходная ошибка через `errors.Is` |
| панику, в том числе в `Error()` возвращённой ошибки | ничего: исполнение обрывается | `*Error` с `KindHostAbort`, причина `*sandbox.HostPanicError` (Go-стек — в поле `Stack`) |

Отмена `ctx` вызывающего во время запуска даёт `KindTimeout` с причиной `context.Cause(ctx)`, даже если
отмену увидел тул. Исчерпанный `Limits.Timeout` — `KindTimeout` с причиной `sandbox.ErrScriptTimeout`:
`errors.Is` отличает его от дедлайна контекста. Собственный `context.DeadlineExceeded` тула — это
обрыв: `KindHostAbort`, хотя `errors.Is(err, context.DeadlineExceeded)` тоже истинно.

### Настройки

- `Request.AsFunction` — исполнить `Source` как тело асинхронной функции: `return` и `await` на верхнем
  уровне, результат — значение `return`. Номера строк в стеке не сдвигаются. Обёртка текстовая, тело
  может из неё выйти; на безопасность это не влияет.
- `Limits.MaxLogBytes = sandbox.NoLog` — не копить `console.log` (`LogsTruncated` становится `true` при
  первой строке). Каждая строка лога стоит длину + 1 байт предела.
- `Limits.MaxSourceBytes` — длина `Source`, по умолчанию 1 МиБ; длиннее — `KindSourceLimit`.
- `Options.MaxMemoryBytes` — не больше `sandbox.MaxEngineMemory` (512 МиБ).
- `Limits.Memory` — не меньше `sandbox.MinMemory` (256 КиБ), `Limits.StackBytes` — не меньше
  `sandbox.MinStackBytes` (64 КиБ); меньшие значения — ошибка запроса.
- `Options.CloseOnContextDone` — отмена `ctx` обрывает гостя сразу, даже внутри долгого вызова на C, и
  `Run` гарантированно возвращается; цена — плотные циклы JS в ~6,5 раза медленнее. Без него `Run`
  возвращается на ближайшем опросе срока; хосту, которому нужна гарантия, — этот флаг или сторож по стене
  с перезапуском процесса (`docs/sandbox-spec.md`, «Возврат `Run`»).
- `Options.BytecodeCacheBytes` — кэш скомпилированных скриптов с пределом по памяти: повторный запуск того же
  текста загружает байткод вместо компиляции. По умолчанию выключен; полезен, когда скриптов мало, а запусков
  много. Байткод занимает примерно в четыре раза больше текста; экземпляр с ним может занять до 8 МиБ сверх
  `MaxMemoryBytes`. Устройство и доверие к байткоду —
  [`docs/bytecode-cache.md`](../docs/bytecode-cache.md).
- `Error.Trapped` — исход определён по флагам после ловушки wasm (недосмотренный путь отказа в C);
  экземпляр уже закрыт, такие исходы стоит считать отдельно.
- `Request.Profile` — профиль времени JS в `Result.Profile`, только для разработки
  ([`docs/sandbox-profiler.md`](../docs/sandbox-profiler.md)). Без программирования:
  `go run ./cmd/qjsprofile script.js inputs.jsonl`.
- `Request.Now` — от 1970 до 2262 года, иначе `Run` возвращает ошибку запроса.

### Рекомендуемый режим

По умолчанию (`Options.PoolSize` 0) каждый запуск идёт на свежем экземпляре wasm, который закрывается
после него: если ошибка QuickJS испортит кучу, порча не перейдёт в следующий запуск, а данные одного
скрипта не останутся в памяти, доступной другому. Цена — создание экземпляра, p95 около 0,2 мс; на
скрипте средней величины пропускная способность ниже пула на 4–23 %, на `1 + 1` — в 2,5–4,4 раза
(цифры — `docs/sandbox-results.md`, «Экземпляр на запуск»). Пул включает положительный `PoolSize`;
экземпляр и тогда закрывается после любого исхода с пределом (память, срок, отмена, обрыв, ловушка).

### Известные ограничения v0.2.0

Полный список — `docs/sandbox-spec.md`, «Известные ограничения v0.2.0». Главное:

- без `CloseOnContextDone` `Run` возвращается только на опросе срока; долгий вызов на C (до ~0,25 с при 112 МиБ) доходит до
  конца, зацикливание вне списков сборщика не останавливает ничто — нужен этот флаг или сторож хоста;
- отказ памяти в async-коде может дать ловушку wasm: исход `memory` с `Error.Trapped`;
- на путях отказа памяти бывают утечки; такой экземпляр в пул не возвращается;
- `Input` и `Source` не входят в `Limits.Memory`: размер `Input` ограничивает хост;
- в режиме пула скрипты разных арендаторов делят экземпляр;
- проверено на darwin/arm64, linux/amd64 только собран.

## Сборка qjs.wasm

```sh
make -C sandbox wasm   # scripts/build-wasm.sh
make -C sandbox test
make -C sandbox bench
make -C sandbox check-build
```

Скрипт берёт QuickJS-ng из подмодуля `qjswasm/quickjs` (закреплённый коммит), применяет
`csrc/quickjs-sandbox.patch`, `csrc/quickjs-profile.patch`, `csrc/quickjs-alloc.patch` и `csrc/quickjs-regexp.patch`
([ускорение регулярок](../docs/regexp-speed.md)), собирает с `csrc/sandbox.c` закреплёнными wasi-sdk 34.0 и binaryen 133.
Архивы инструментов кэшируются в `.toolchain/cache` в корне репозитория (скачиваются без прав
администратора); на каждой сборке их sha256 сверяется заново, и инструменты распаковываются в чистую
`sandbox/build/toolchain`. `make -C sandbox check-build` проверяет, что подложенный `clang` не
исполняется, а подменённый архив отвергается. Собранный `qjs.wasm` лежит в репозитории и встраивается в
пакет (`go:embed`).
