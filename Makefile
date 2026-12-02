# gsx developer tasks. Use tabs for recipe indentation.
.PHONY: test check lint cover cover-html examples ci ci-gomod ci-playground ci-examples ci-playbundle ci-format reload-probe bench-lsp go-bump

# COUNT is the go-test cache control. -count=1 disables the test cache so every
# run re-executes — the authoritative behaviour `ci` uses to mirror GitHub CI.
# `make check` overrides it to empty, letting the cache skip unchanged packages.
COUNT ?= -count=1

# PARALLEL caps the per-package t.Parallel concurrency. The default (GOMAXPROCS,
# 32 on this machine) is actively counterproductive here: `gen` and
# internal/codegen spend most of their time inside packages.Load, and each
# `go list` internally saturates every core. Running 32 of them at once thrashes
# — measured on `go test ./... -count=1`:
#
#   -parallel 32 (default) : 292s wall, 1443s sys
#   -parallel 8            : 259s wall,  808s sys
#   -parallel 4            : 232s wall,  636s sys
#
# A test that takes 1.46s alone takes 52.4s under the default fan-out (36x).
PARALLEL ?= -parallel 4

test:
	go test ./... -count=1 $(PARALLEL)

# Mirrors .github/workflows/ci.yml (minus the VitePress docs build, which clones
# the external site repo). Run before merging to main; this is the authoritative,
# uncached run (-count=1). For the inner dev loop use `make check` instead.
#
# Examples are regenerated FIRST, serially: the playground module embeds
# examples.json (`//go:embed` in playground/server/presets.go), so its build
# must not race the regeneration. The drift check reads the just-written files.
# The three remaining lanes are independent, so `make -j3` runs them in parallel
# — the long pole is `ci-gomod` (the gen/ e2e suite), under which the ~7s
# playground build+test and the ~1s format check overlap for free.
ci:
	$(MAKE) ci-examples
	$(MAKE) ci-playbundle
	$(MAKE) -j3 ci-gomod ci-playground ci-format

# Fast inner-loop check: the SAME checks as `ci` PLUS `lint` (which `ci` omits —
# it's a separate GitHub job), so the golangci-lint failures that only surface in
# CI are caught here first. Lets the Go test cache serve unchanged packages (drops
# -count=1), so a repeat run after editing one package only re-tests that package
# and its dependents. The cache is content-keyed over each test binary's import
# closure, so your edits always re-run the tests they affect — no stale-pass risk
# for code you are changing. GitHub CI's -count=1 run (and `make ci`) remain the
# authoritative gate.
check:
	$(MAKE) ci COUNT=
	$(MAKE) lint

lint:
	golangci-lint run ./...
	cd playground/server && golangci-lint run ./...

# Manual, repeatable local test of `gsx dev`'s browser-reload behavior (NOT in
# `ci` — it spawns a live dev loop). Asserts that introducing a .gsx/main.go
# error posts the overlay and fixing it posts a reload. Pass FRESH=--fresh to
# re-scaffold the throwaway app. See dev/reload-probe/README.md.
reload-probe:
	bash dev/reload-probe/run.sh $(FRESH)

# Language-server benchmark (NOT in `ci`, and outside `go test ./...`): runs
# `gsx lsp` as a subprocess over JSON-RPC through the scenarios of
# docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md section 3,
# cold and warm, against generated presets (S, 2S, M, L; cached under
# $TMPDIR/gsx-lspbench) or an external module with MODULE=/path/to/module
# (probe positions from PROBES, default MODULE/lspbench.json). Writes
# benchstat lines to BENCH_OUT and a p50/p95 table next to it, e.g.
#   make bench-lsp BENCH_PRESET=M BENCH_COUNT=20
#   make bench-lsp MODULE=~/work/eos PROBES=eos.json SCENARIOS=definition,references
#   benchstat old.txt .lspbench/bench.txt
BENCH_PRESET ?= S,M
BENCH_COUNT ?= 20
BENCH_OUT ?= .lspbench/bench.txt
bench-lsp:
	mkdir -p $(dir $(BENCH_OUT))
	go run ./cmd/gsx-lspbench run \
		$(if $(MODULE),-module $(MODULE) $(if $(PROBES),-probes $(PROBES)),-preset $(BENCH_PRESET)) \
		-count $(BENCH_COUNT) $(if $(SCENARIOS),-scenarios $(SCENARIOS)) \
		-o $(BENCH_OUT) -summary $(basename $(BENCH_OUT)).md -server-log $(basename $(BENCH_OUT)).log

# Root module: build, vet, test. The long pole by a wide margin — `gen` (~264s)
# and internal/codegen (~260s) run concurrently and ARE the suite; every other
# package finishes in under a second. Both are dominated by packages.Load: the
# 85-package / 205k-line gsx runtime closure is re-parsed and re-type-checked
# once per test Module (803 loads across the two packages). See CLAUDE.md
# "Test performance" before adding tests that open a codegen.Module.
# GSX_REQUIRE_GENERIC_METHODS=1 promotes the go1.27 generic-method tests from
# skip to FAILURE, so the lane can never green-light while silently testing
# nothing (GO_VERSION in ci.yml; the same PATH-local go is expected here).
ci-gomod:
	go build ./...
	go vet ./...
	GSX_REQUIRE_GENERIC_METHODS=1 go test ./... $(COUNT) $(PARALLEL)

# playground/server is a separate Go module.
ci-playground:
	cd playground/server && go build ./... && go test ./... $(COUNT)

# Regenerate the example artifacts and fail if they drift from what's committed
# (the generator is the source of truth). Run before the parallel lanes in `ci`:
# the playground module embeds examples.json, so its build must not race the regen.
# Note: docs/guide/examples.md is intentionally omitted from the drift check —
# the flat gallery page is retired; all examples are routed into the Syntax pages.
ci-examples:
	$(MAKE) examples
	@if ! git diff --exit-code -- docs/examples.json playground/server/examples.json docs/guide/syntax/_generated; then \
		echo "examples artifacts are stale — run 'make examples' and commit the result"; \
		exit 1; \
	fi

# gofmt + gsx fmt must stay clean (see the format gate note in ci.yml).
ci-format:
	@files=$$(gofmt -l $$(git ls-files '*.go' | grep -v /testdata/)); \
	if [ -n "$$files" ]; then echo "these Go files need gofmt:"; echo "$$files"; exit 1; fi
	go run ./cmd/gsx fmt -l .

# Honest cross-package coverage: -coverpkg attributes the corpus's in-process
# codegen execution (run via internal/corpus) to internal/codegen, which a plain
# per-package -cover does not. Prints the total at the end.
cover:
	go test -coverpkg=./... -coverprofile=cover.out ./... -count=1 $(PARALLEL)
	go tool cover -func=cover.out | tail -1

cover-html: cover
	go tool cover -html=cover.out

# Regenerate the playground's embedded type bundle (the gsx runtime's export data
# the WASM playground type-checks snippets against) and fail if it drifts from
# what's committed — otherwise a new runtime symbol (a method on Attrs, a type
# like Toggle) is undefined in the playground until someone notices. Serial like
# ci-examples: the bundle is `//go:embed`ded, so its regeneration must not race
# the test build. The bundle records the toolchain version, so it must be
# regenerated with the Go pinned in ci.yml (GO_VERSION) or it will drift.
ci-playbundle:
	go generate ./playground/playbundle
	@if ! git diff --exit-code -- playground/playbundle/playground.typebundle; then \
		echo "playground.typebundle is stale — run 'go generate ./playground/playbundle' and commit the result"; \
		exit 1; \
	fi

examples:
	go run ./cmd/gsx-examples

# go-bump moves every exact Go pin from GO_VERSION in ci.yml to NEW, a newer
# patch of the same minor, and regenerates playground.typebundle (its bytes
# depend on the toolchain). Run it with go$(NEW) on PATH:
#   make go-bump NEW=1.27.4
# A minor upgrade also moves typebundle's maxLanguageVersion; do that by hand.
GO_PIN_FILES := .github/workflows/ci.yml .github/workflows/deploy-playground-server.yml \
	playground/server/Dockerfile internal/typebundle/typebundle.go \
	playground/playbundle/playbundle.go playground/playbundle/playbundle_test.go
go-bump:
	@test -n "$(NEW)" || { echo "usage: make go-bump NEW=1.27.x"; exit 2; }
	@old=$$(sed -n "s/^  GO_VERSION: '\(.*\)'/\1/p" .github/workflows/ci.yml); \
	case "$(NEW)" in "$${old%.*}".*) ;; *) echo "go-bump: $(NEW) is not a patch of $$old"; exit 2;; esac; \
	test "$$(go env GOVERSION)" = "go$(NEW)" || { echo "go-bump: PATH go is $$(go env GOVERSION), want go$(NEW)"; exit 2; }; \
	perl -pi -e "s/\Q$$old\E\b/$(NEW)/g" $(GO_PIN_FILES)
	go generate ./playground/playbundle
