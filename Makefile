.PHONY: all check build test lint

all: check

check: build test lint

build:
	go build -v ./...

# -coverpkg names the module path, not ./..., because .envrc puts the
# module cache under .direnv/ and ./... would match every dependency.
test:
	gotestsum --junitfile=junit.xml --format=standard-verbose -- \
		-race -timeout 2m -covermode=atomic -coverpkg=golang.ngrok.com/muxado/v2/... -coverprofile=cover.out ./...

lint:
	golangci-lint run ./... --tests=false
