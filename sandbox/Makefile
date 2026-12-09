.PHONY: wasm test bench

# Воспроизводимая сборка qjs.wasm (инструменты закреплены в скрипте).
wasm:
	./scripts/build-wasm.sh

test:
	go test -race ./...

bench:
	go test -run=^$$ -bench=. -benchmem ./...
