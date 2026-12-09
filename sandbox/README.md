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
		return callTool(ctx, name, args) // sandbox.Abort(err) — обрыв, который скрипт не перехватит
	}),
	Now:    time.Now(), // Date.now() скрипта
	Seed:   42,         // зерно Math.random
	Limits: sandbox.Limits{Timeout: time.Second, Memory: 64 << 20},
})
var se *sandbox.Error
if errors.As(err, &se) {
	// se.Kind: syntax, script, timeout, memory, stack, bridge_limit, output_limit, host_abort
}
_ = res.Value // JSON результата: значение последнего выражения скрипта
_ = res.Logs  // console.log
_ = res.Usage // JSDuration, BridgeDuration, PeakMemoryBytes, BridgeCalls
```

`sandbox.Run(ctx, req)` — то же на движке по умолчанию.

## Сборка qjs.wasm

```sh
make -C sandbox wasm   # scripts/build-wasm.sh
make -C sandbox test
make -C sandbox bench
```

Скрипт берёт QuickJS-ng из подмодуля `qjswasm/quickjs` (закреплённый коммит), применяет
`csrc/quickjs-sandbox.patch`, собирает с `csrc/sandbox.c` закреплёнными wasi-sdk 34.0 и binaryen 133.
Инструменты кладутся в `.toolchain/` в корне репозитория (скачиваются с проверкой sha256, без прав
администратора). Собранный `qjs.wasm` лежит в репозитории и встраивается в пакет (`go:embed`).
