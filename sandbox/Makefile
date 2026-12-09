.PHONY: wasm test bench check-build

# Воспроизводимая сборка qjs.wasm (инструменты закреплены в скрипте).
wasm:
	./scripts/build-wasm.sh

test:
	go test -race ./...

bench:
	go test -run=^$$ -bench=. -benchmem ./...

# Проверка скрипта сборки на подложенных инструментах и подменённом архиве.
check-build:
	./scripts/test-build-wasm.sh
