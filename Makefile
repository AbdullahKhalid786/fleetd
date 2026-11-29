.PHONY: build test lint proto

build:
	go build -o bin/ ./cmd/...

test:
	go test -race ./...

# buf lint errors on a module with no .proto files, so skip it until protos exist.
lint:
	go vet ./...
	@if find api -name '*.proto' | grep -q .; then buf lint; else echo "skipping buf lint: no .proto files yet"; fi

proto:
	buf generate
