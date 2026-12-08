BENCH ?= .
BENCH_FLAGS ?= -benchmem

# Directories containing independent Go modules.
MODULE_DIRS = . ./benchmarks

.PHONY: all check build test lint benchmarks benchmarks-muxado benchmarks-compare tidy

all: check

check: build test lint

build:
	@$(foreach dir,$(MODULE_DIRS), ( \
		echo "[build] $(dir)" && \
		cd $(dir) && go build -v ./... \
	) &&) true

# -coverpkg names the module path, not ./..., because .envrc puts the
# module cache under .direnv/ and ./... would match every dependency.
test:
	@echo "[test] ." && gotestsum --junitfile=junit.xml --format=standard-verbose -- \
		-race -timeout 2m -covermode=atomic -coverpkg=golang.ngrok.com/muxado/v2/... -coverprofile=cover.out ./...
	@echo "[test] ./benchmarks" && (cd ./benchmarks && go test -v -race -cover -timeout 2m ./...)

lint:
	@echo "[lint] ." && golangci-lint run ./...
	@echo "[lint] ./benchmarks" && (cd ./benchmarks && golangci-lint run ./...)

tidy:
	@$(foreach dir,$(MODULE_DIRS), ( \
		echo "[tidy] $(dir)" && \
		cd $(dir) && go mod tidy \
	) &&) true

benchmarks-muxado:
	@pkgs=$$(go list ./...) || exit 1; \
	for pkg in $$pkgs; do \
		go test '-bench=$(BENCH)' -run="^$$" $(BENCH_FLAGS) "$$pkg" || exit 1; \
	done

benchmarks-compare:
	@cd ./benchmarks && \
	pkgs=$$(go list ./...) || exit 1; \
	for pkg in $$pkgs; do \
		go test '-bench=$(BENCH)' -run="^$$" $(BENCH_FLAGS) "$$pkg" || exit 1; \
	done

benchmarks: benchmarks-muxado benchmarks-compare
