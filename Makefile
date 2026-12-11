# Local development helpers. The Docker image doesn't need any of these.

.DEFAULT_GOAL := web

SWITCHYARD_REPO   ?= https://github.com/NVIDIA-NeMo/Switchyard
SWITCHYARD_DIR    := third_party/switchyard
VERSION           ?= $(patsubst v%,%,$(shell git describe --tags --always --dirty 2>/dev/null || echo dev))
IMAGE             ?= yardmaster:$(VERSION)

.PHONY: web build test check image clean switchyard guest

switchyard:     ## build the embedded guest at SHA, or resolve Switchyard main once
	@set -eu; \
	sha="$(SHA)"; \
	if [ -z "$$sha" ]; then sha=$$(git ls-remote "$(SWITCHYARD_REPO)" refs/heads/main | cut -f1); fi; \
	test -n "$$sha"; \
	git init -q "$(SWITCHYARD_DIR)"; \
	git -C "$(SWITCHYARD_DIR)" fetch --depth=1 "$(SWITCHYARD_REPO)" "$$sha"; \
	git -C "$(SWITCHYARD_DIR)" checkout --detach FETCH_HEAD; \
	test "$$(git -C "$(SWITCHYARD_DIR)" rev-parse HEAD)" = "$$sha"; \
	cd "$(SWITCHYARD_DIR)"; \
	rustup target add wasm32-wasip1; \
	cargo build --locked --release --target wasm32-wasip1 -p switchyard-ffi; \
	mkdir -p bindings/go/internal/wasm; \
	cp target/wasm32-wasip1/release/switchyard_ffi.wasm bindings/go/internal/wasm/switchyard.wasm; \
	printf '%s\n' "$$sha" > ../switchyard.sha

web:            ## build the UI into the Go embed folder
	cd web && npm ci && npm run build
	rm -rf internal/httpapi/dist/assets internal/httpapi/dist/index.html internal/httpapi/dist/favicon.svg
	cp -r web/dist/. internal/httpapi/dist/

guest:
	@test -f third_party/switchyard.sha || { echo "the Switchyard WASM guest is missing: run make switchyard first"; exit 1; }

build: guest web ## build the yardmaster binary
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION) -X main.switchyardVersion=$$(cat third_party/switchyard.sha)" -o yardmaster ./cmd/yardmaster

test: guest     ## run the Go tests
	go test ./...

check: guest    ## every check to pass before committing
	go vet ./...
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; echo "run gofmt -w on the files above"; exit 1; }
	go test ./...
	cd web && npm run build

image:          ## build the Docker image, tagged with its versions and as yardmaster:latest
	@set -eu; \
	sha="$(SHA)"; \
	if [ -z "$$sha" ]; then sha=$$(git ls-remote "$(SWITCHYARD_REPO)" refs/heads/main | cut -f1); fi; \
	test -n "$$sha"; \
	docker build --build-arg VERSION=$(VERSION) --build-arg SWITCHYARD_COMMIT="$$sha" -t $(IMAGE) -t yardmaster:latest .
	@echo "built $(IMAGE)"

clean:
	rm -rf yardmaster web/dist internal/httpapi/dist/assets internal/httpapi/dist/index.html internal/httpapi/dist/favicon.svg
