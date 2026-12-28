BENCH ?= .
BENCH_FLAGS ?= -benchmem

# Directories containing independent Go modules.
MODULE_DIRS = . ./benchmarks

.PHONY: all check build test lint benchmarks benchmarks-muxado benchmarks-compare tidy interop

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

# The interop module tests the working tree against released versions. It is
# not in MODULE_DIRS, so build, test, lint and tidy leave it out: it only
# builds once interop/run.sh has exported the released version into
# interop/old. `make interop` tests, lints and tidy-checks it instead.
INTEROP_BASES ?= v2.1.0 v2.0.0

# TestHeartbeat runs without -race: every release so far has a data race on
# the DATA frame header when a stream closes while the session writer still
# holds the frame, and heartbeats trip over it. Drop the exception in the PR
# that fixes that race.
interop:
	@for base in $(INTEROP_BASES); do \
		./interop/run.sh $$base -race -skip '^TestHeartbeat$$' && \
		./interop/run.sh $$base -run '^TestHeartbeat$$' || exit 1; \
	done
	@echo "[lint] ./interop" && (cd ./interop && golangci-lint run .)
	@echo "[tidy] ./interop" && (cd ./interop && go mod tidy -diff)
