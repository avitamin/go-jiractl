.DEFAULT_GOAL := build

GO ?= go
VERSION ?= dev

.PHONY: build test check hooks-test mock build-write-preview

mock: build
	$(GO) build -o build/jira-mock ./cmd/jira-mock
	./build/jira-mock --jiractl ./build/jiractl

hooks-test:
	PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s scripts -p 'test_*hook.py' -v

build:
	$(GO) build -ldflags '-X github.com/avitamin/go-jiractl/internal/buildinfo.Version=$(VERSION)' -o build/jiractl ./cmd/jiractl

build-write-preview:
	@test "$$($(GO) env GOOS)" = linux || { echo 'build-write-preview requires GOOS=linux (including WSL)' >&2; exit 1; }
	$(GO) build -tags jiractl_write -ldflags '-X github.com/avitamin/go-jiractl/internal/buildinfo.Version=$(VERSION)' -o build/v0.2/jiractl ./cmd/jiractl

test:
	$(GO) test ./...

check:
	$(MAKE) hooks-test
	@files="$$("$$($(GO) env GOROOT)/bin/gofmt" -l cmd internal contracts)" && test -z "$$files" || { echo 'Run go fmt ./...'; exit 1; }
	$(GO) vet ./...
	$(GO) test ./...
	$(GO) test -race ./...
	$(GO) test -tags jiractl_write ./internal/cli ./cmd/jiractl
	$(GO) mod tidy -diff
	$(MAKE) build
