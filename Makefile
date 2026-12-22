.PHONY: build test lint demo

build:
	go build -o bin/prtab ./cmd/prtab

test:
	go test -race ./...

lint:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "$$unformatted"; exit 1; fi
	go vet ./...

demo:
	go run ./cmd/prtab demo
