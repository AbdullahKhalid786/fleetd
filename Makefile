.PHONY: build test property lint proto firmware hwtest agent-linux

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

# ESP32 firmware (arduino-cli + esp32 core). Each sketch's merged image (bootloader + partitions +
# app in one file, written at 0x0) ends up in firmware/<sketch>/build/<sketch>.merged.bin.
FQBN := esp32:esp32:esp32s3
SKETCHES := golden crashloop

firmware:
	@for s in $(SKETCHES); do \
		echo "== $$s"; \
		arduino-cli compile --fqbn $(FQBN) --output-dir firmware/$$s/build firmware/$$s || exit 1; \
		cp firmware/$$s/build/$$s.ino.merged.bin firmware/$$s/build/$$s.merged.bin; \
	done

# Hardware tests (build tag `hardware`): run on the agent host with the devices from
# deploy/agent.hardware.yaml attached. Sequential (-p 1): packages share the same physical devices.
hwtest: firmware
	go test -tags hardware -count=1 -p 1 -timeout 60m -v ./internal/driver/... ./internal/recovery/...

# Static fleet-agent binaries for Linux agent hosts (no cgo: go.bug.st/serial is pure Go on Linux).
agent-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/fleet-agent-linux-amd64 ./cmd/fleet-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/fleet-agent-linux-arm64 ./cmd/fleet-agent
