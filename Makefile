.PHONY: build test property lint proto

build:
	go build -o bin/ ./cmd/...

test:
	go test -race ./...

# The 10,000-operation property test alone, verbose so its summary prints.
# (It also runs as part of `make test`; `go test -short` skips it.)
property:
	go test -race -count=1 -run TestProperty -v ./internal/scheduler

# buf lint errors on a module with no .proto files, so skip it until protos exist.
lint:
	go vet ./...
	@if find api -name '*.proto' | grep -q .; then buf lint; else echo "skipping buf lint: no .proto files yet"; fi

proto:
	buf generate
