# Build, check, and test wisp. `make help` lists the targets.

GO   ?= go
NICE ?= nice -n 10

PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

# Every Go module in the repository that git tracks or would track (new modules count, ignored directories do not).
MODULES := $(sort $(patsubst %/,%,$(dir $(shell git ls-files --cached --others --exclude-standard -- ':(glob)**/go.mod'))))

.PHONY: help build test vet cross ci e2e vt-update dist clean

help:
	@echo "build            build bin/wisp"
	@echo "test             go test in every module: $(MODULES)"
	@echo "vet              go vet, gofmt check, and staticcheck (if installed) in every module"
	@echo "cross            build, vet, and compile tests of every module for: $(PLATFORMS)"
	@echo "ci               vet, test, and cross"
	@echo "e2e              end-to-end tests locally against bin/wisp"
	@echo "vt-update V=x.y.z  translate libghostty-vt release x.y.z into the vt module"
	@echo "dist VERSION=v1.2.3  build the release archives into dist/"
	@echo "web              rebuild the web UI in webui/dist (needs Node and npm)"
	@echo "clean            remove bin/"
	@echo
	@echo "Variables: RUN=regexp narrows test and e2e."
	@$(if $(wildcard Makefile.local),$(MAKE) --no-print-directory -s local-help,true)

build:
	@echo "$(GO) build -o bin/wisp ./cmd/wisp"
	@CGO_ENABLED=0 $(NICE) $(GO) build -trimpath -o bin/wisp ./cmd/wisp

test:
	@for m in $(MODULES); do \
		echo "== test $$m"; \
		(cd $$m && $(NICE) $(GO) test $(if $(RUN),-run '$(RUN)') ./...) || exit 1; \
	done

# GOVET vets the current module's packages. wasm2go emits unreachable returns in the translated engine, so that generated
# package is vetted without that one analyzer and is skipped by staticcheck.
ENGINE_PKG := github.com/nmeilick/wisp/vt/internal/engine
GOVET = pk=$$($(GO) list ./... | grep -vx '$(ENGINE_PKG)'); $(NICE) $(GO) vet $$pk && \
	if $(GO) list ./... | grep -qx '$(ENGINE_PKG)'; then $(NICE) $(GO) vet -unreachable=false $(ENGINE_PKG); fi
STATICCHECK = pk=$$($(GO) list ./... | grep -vx '$(ENGINE_PKG)'); $(NICE) staticcheck $$pk

vet:
	@for m in $(MODULES); do \
		echo "== vet $$m"; \
		(cd $$m && $(GOVET)) || exit 1; \
	done
	@files=$$(git ls-files --cached --others --exclude-standard -- '*.go' | while read -r f; do [ -f "$$f" ] && echo "$$f"; done); \
	bad=$$(gofmt -l $$files) || { echo "vet: gofmt could not read every file (errors above)"; exit 1; }; \
	if [ -n "$$bad" ]; then echo "gofmt -w needed for:"; echo "$$bad"; exit 1; fi
	@if command -v staticcheck >/dev/null 2>&1; then \
		for m in $(MODULES); do \
			echo "== staticcheck $$m"; \
			(cd $$m && $(STATICCHECK)) || exit 1; \
		done; \
	else \
		echo "vet: staticcheck is not installed; skipped (go install honnef.co/go/tools/cmd/staticcheck@latest)"; \
	fi

# `go test -c -o /dev/null` compiles and links every test binary without keeping it, so test files must build too.
cross:
	@for p in $(PLATFORMS); do \
		for m in $(MODULES); do \
			echo "== cross $$p $$m"; \
			(cd $$m && export GOOS=$${p%/*} GOARCH=$${p#*/} CGO_ENABLED=0 && \
				$(NICE) $(GO) build ./... && \
				$(GOVET) && \
				$(NICE) $(GO) test -c -o /dev/null ./...) || exit 1; \
		done; \
	done

ci: vet test cross

e2e: build
	@if [ -x bin/wisp ]; then export WISP_E2E_BIN="$(CURDIR)/bin/wisp"; fi; \
	$(NICE) $(GO) test -count=1 $(if $(RUN),-run '$(RUN)') ./test/...

# The engine's update command (docs/architecture.md section 3.1); it needs Zig and wasm2go.
vt-update:
	@if [ -z "$(V)" ]; then echo "usage: make vt-update V=x.y.z (the libghostty-vt release)"; exit 2; fi
	@cd vt && $(GO) run ./internal/update $(V)

dist:
	@if [ -z "$(VERSION)" ]; then echo "usage: make dist VERSION=v1.2.3"; exit 2; fi
	@scripts/dist.sh "$(VERSION)"

clean:
	rm -rf bin dist

# The web UI (package webui) embeds webui/dist, built from webui/frontend; commit the rebuilt dist. Needs Node and npm.
.PHONY: web
web:
	cd webui/frontend && $(NICE) npm ci --no-audit --no-fund && $(NICE) npm run check && $(NICE) npm run build

# Makefile.local is git-ignored and holds targets for a developer's own machines, such as remote test runs.
-include Makefile.local
