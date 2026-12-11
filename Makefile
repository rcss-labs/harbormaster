# Evaluated once: a recursive `?=` would re-run git describe after `build` dirties the tree,
# so the binary and the image tag could disagree.
ifeq ($(origin VERSION),undefined)
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
endif
ifeq ($(origin COMMIT),undefined)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
endif
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)

.PHONY: build test lint test-db test-kv run run-mcp run-split split-smoke e2e tf-check test-it-exec staticcheck \
	image check-image release release-check scanner-image check-scanner-image mcp-image check-mcp-image agent-image check-agent-image run-agent vulncheck icons check-notices soak \
	floci-selfcheck floci-up floci-seed floci-serve floci-check floci-mcp-check floci-sanity floci-down


build:
	if [ -f web/package.json ]; then npm --prefix web ci && npm --prefix web run build; fi
	go build -ldflags "$(LDFLAGS)" -o bin/harbormaster ./cmd/harbormaster
	go build -ldflags "$(LDFLAGS)" -o bin/harbormaster-mcp ./cmd/harbormaster-mcp
	go build -ldflags "$(LDFLAGS)" -o bin/harbormaster-agent ./cmd/harbormaster-agent

test:
	go test -timeout 30m ./...
	if [ -f web/package.json ]; then npm --prefix web test -- --run; fi

lint:
	@unformatted="$$(gofmt -l cmd internal)"; if [ -n "$$unformatted" ]; then echo "gofmt needed for:"; echo "$$unformatted"; exit 1; fi
	go vet ./...
	$(MAKE) staticcheck
	if [ -f web/package.json ]; then npm --prefix web run lint && npm --prefix web run typecheck; fi
	tools/check-notices.sh

test-db:
	if docker inspect hm-test-pg >/dev/null 2>&1; then \
		docker start hm-test-pg && \
		echo "hm-test-pg already exists; reusing it (check its port/credentials with: docker port hm-test-pg)"; \
	else \
		docker run -d --name hm-test-pg -e POSTGRES_PASSWORD=hm -p 54329:5432 postgres:16.16-alpine && \
		echo "export HM_TEST_DATABASE_URL=postgres://postgres:hm@127.0.0.1:54329/postgres?sslmode=disable"; \
	fi

# test-kv starts (or reuses) one Valkey and one Redis container, pinned to the floor versions the design supports
# (tools/kv-images.txt, also read by tools/split-smoke.sh), so a command added in a newer release fails locally. Ports
# are fixed so HM_TEST_KV_URLS is stable.
test-kv:
	@grep -v '^#' tools/kv-images.txt | while read -r engine name image port; do \
		if docker inspect "$$name" >/dev/null 2>&1; then \
			docker start "$$name" >/dev/null; \
		else \
			docker run -d --name "$$name" -p "127.0.0.1:$$port:6379" "$$image" >/dev/null; \
		fi; \
	done
	@echo "export HM_TEST_KV_URLS=redis://127.0.0.1:63791,redis://127.0.0.1:63792"

run:
	HM_FAKE_AWS=1 $(if $(filter 1,$(HM_AGENT)),HM_AGENT_URL=http://127.0.0.1:8484 HM_AGENT_CUSTOM_REVIEWS=true )HM_LISTEN=127.0.0.1:8480 HM_COOKIE_SECURE=false HM_SESSION_KEY=dev-session-key HM_DATABASE_URL="$(HM_TEST_DATABASE_URL)" go run ./cmd/harbormaster serve

# run-mcp runs the MCP gateway against a local `make run` (Harbormaster on 8480); see README "Run the gateway locally".
run-mcp:
	HM_MCP_LISTEN=127.0.0.1:8481 HM_MCP_UPSTREAM_URL=http://127.0.0.1:8480 HM_MCP_PUBLIC_URL=http://127.0.0.1:8481 HM_MCP_TRUSTED_PROXY=false go run ./cmd/harbormaster-mcp serve

# run-agent runs the agent service on a canned model against a local `make run` (Harbormaster on 8480). Start that
# with HM_AGENT=1 make run to switch the chat on; the fake provider needs the loopback upstream used here.
run-agent:
	HM_AGENT_LISTEN=127.0.0.1:8484 HM_AGENT_UPSTREAM_URL=http://127.0.0.1:8480 HM_AGENT_FAKE_PROVIDER=true HM_AGENT_TRUSTED_PROXY=false go run ./cmd/harbormaster-agent serve

# run-split runs web (8480), poller (8482) and coordinator (8483) as three processes on fake AWS data; see tools/run-split.sh.
run-split:
	tools/run-split.sh

# split-smoke runs web, two pollers and the coordinator as real processes on fake AWS data against Postgres and a
# private Valkey (default) or Redis container, and checks leases, kicks, focus, the cache, takeover and a store outage.
# Pass ENGINE=redis for the other engine. About two minutes; see tools/split-smoke.sh.
ENGINE ?= valkey
split-smoke:
	tools/split-smoke.sh --engine $(ENGINE)

# e2e builds the binary, recreates the dedicated schema (tools/e2eschema; HM_E2E_SCHEMA, default hm_e2e) so each
# run starts empty, then runs the Playwright smoke and flow specs against `serve --fake-aws`. Playwright wipes
# web/test-results on every run, so a failed run's traces and screenshots are copied to web/test-results-failed/<time>.
e2e:
	@if [ -z "$$HM_TEST_DATABASE_URL" ]; then \
		echo "make e2e: HM_TEST_DATABASE_URL is not set; run 'make test-db' and export the URL it prints" >&2; \
		exit 2; \
	fi
	@e2e_port="$${HM_E2E_PORT:-8481}"; if lsof -iTCP:"$$e2e_port" -sTCP:LISTEN >/dev/null 2>&1; then \
		echo "make e2e: port $$e2e_port is already in use; stop the process listening on it" >&2; \
		exit 2; \
	fi
	@agent_port="$${HM_E2E_AGENT_PORT:-8484}"; if lsof -iTCP:"$$agent_port" -sTCP:LISTEN >/dev/null 2>&1; then \
		echo "make e2e: port $$agent_port (the agent) is already in use; stop the process listening on it" >&2; \
		exit 2; \
	fi
	$(MAKE) build
	@e2e_url="$$(go run ./tools/e2eschema)" || { echo "make e2e: could not prepare the e2e schema" >&2; exit 1; }; \
	cd web && rm -rf test-results && { HM_E2E_DATABASE_URL="$$e2e_url" npx playwright test; status=$$?; \
		if [ $$status -ne 0 ] && [ -d test-results ]; then \
			keep="test-results-failed/$$(date +%Y%m%dT%H%M%S)"; mkdir -p "$$keep" && cp -R test-results/. "$$keep"/ \
				&& echo "make e2e: failure artifacts kept in web/$$keep" >&2; \
		fi; exit $$status; }

tf-check:
	tools/tf-check.sh

# Real-AWS ECS Exec integration test. Export the HM_IT_* variables first (see README "Terminal").
test-it-exec:
	HM_IT_AWS=1 go test ./internal/execbridge/ -run TestIntegration -v

# plan 06
# ARCH is the image architecture. The default matches the module's cpu_architecture = "X86_64"; pass ARCH=arm64
# together with cpu_architecture = "ARM64". check-image runs the image as built (emulated on a different host arch).
ARCH ?= amd64
image:
	docker build --platform linux/$(ARCH) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster:$(VERSION) .

# check-image runs the shipped image when this host can execute it (same architecture, or emulation such as
# binfmt/Rosetta). Otherwise it checks the shipped image's static contract, then builds the same Dockerfile for
# the host architecture and runs the runtime checks on that build. Only the target platform differs, and the
# arch-independent contract (user, healthcheck, distroless, read-only start) is what the checks cover.
check-image:
	@if tools/check-image.sh --can-run harbormaster:$(VERSION); then \
		tools/check-image.sh harbormaster:$(VERSION); \
	else \
		native="$$(docker info --format '{{.Architecture}}' | sed -e 's/aarch64/arm64/' -e 's/x86_64/amd64/')"; \
		echo "check-image: host cannot run harbormaster:$(VERSION); static checks on it, runtime checks on a native $$native build"; \
		CHECK_IMAGE_STATIC_ONLY=1 tools/check-image.sh harbormaster:$(VERSION) && \
		docker build -q --platform linux/$$native --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster:$(VERSION)-check . >/dev/null && \
		tools/check-image.sh harbormaster:$(VERSION)-check; \
	fi

# scanner-image builds the scanner task image (Dockerfile.scanner): the harbormaster-scanner binary plus Syft and
# Grype, downloaded and verified (cosign, signed checksums) inside the build. Nothing is pushed.
scanner-image:
	docker build -f Dockerfile.scanner --platform linux/$(ARCH) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster-scanner:$(VERSION) .

# check-scanner-image follows check-image: runtime checks on the shipped image when this host can execute it,
# otherwise static checks on it and runtime checks on a native build of the same Dockerfile.
check-scanner-image:
	@if tools/check-scanner-image.sh --can-run harbormaster-scanner:$(VERSION) $(VERSION); then \
		tools/check-scanner-image.sh harbormaster-scanner:$(VERSION) $(VERSION); \
	else \
		native="$$(docker info --format '{{.Architecture}}' | sed -e 's/aarch64/arm64/' -e 's/x86_64/amd64/')"; \
		echo "check-scanner-image: host cannot run harbormaster-scanner:$(VERSION); static checks on it, runtime checks on a native $$native build"; \
		CHECK_IMAGE_STATIC_ONLY=1 tools/check-scanner-image.sh harbormaster-scanner:$(VERSION) $(VERSION) && \
		docker build -q -f Dockerfile.scanner --platform linux/$$native --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster-scanner:$(VERSION)-check . >/dev/null && \
		tools/check-scanner-image.sh harbormaster-scanner:$(VERSION)-check $(VERSION); \
	fi

# mcp-image builds the MCP gateway image (Dockerfile.mcp): the harbormaster-mcp binary alone on distroless. Nothing is pushed.
mcp-image:
	docker build -f Dockerfile.mcp --platform linux/$(ARCH) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster-mcp:$(VERSION) .

# check-mcp-image follows check-scanner-image: runtime checks on the shipped image when this host can execute it,
# otherwise static checks on it and runtime checks on a native build of the same Dockerfile.
check-mcp-image:
	@if tools/check-mcp-image.sh --can-run harbormaster-mcp:$(VERSION) $(VERSION); then \
		tools/check-mcp-image.sh harbormaster-mcp:$(VERSION) $(VERSION); \
	else \
		native="$$(docker info --format '{{.Architecture}}' | sed -e 's/aarch64/arm64/' -e 's/x86_64/amd64/')"; \
		echo "check-mcp-image: host cannot run harbormaster-mcp:$(VERSION); static checks on it, runtime checks on a native $$native build"; \
		CHECK_IMAGE_STATIC_ONLY=1 tools/check-mcp-image.sh harbormaster-mcp:$(VERSION) $(VERSION) && \
		docker build -q -f Dockerfile.mcp --platform linux/$$native --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster-mcp:$(VERSION)-check . >/dev/null && \
		tools/check-mcp-image.sh harbormaster-mcp:$(VERSION)-check $(VERSION); \
	fi

# agent-image builds the agent service image (Dockerfile.agent): the harbormaster-agent binary alone on distroless. Nothing is pushed.
agent-image:
	docker build -f Dockerfile.agent --platform linux/$(ARCH) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster-agent:$(VERSION) .

# check-agent-image follows check-scanner-image: runtime checks on the shipped image when this host can execute it,
# otherwise static checks on it and runtime checks on a native build of the same Dockerfile.
check-agent-image:
	@if tools/check-agent-image.sh --can-run harbormaster-agent:$(VERSION) $(VERSION); then \
		tools/check-agent-image.sh harbormaster-agent:$(VERSION) $(VERSION); \
	else \
		native="$$(docker info --format '{{.Architecture}}' | sed -e 's/aarch64/arm64/' -e 's/x86_64/amd64/')"; \
		echo "check-agent-image: host cannot run harbormaster-agent:$(VERSION); static checks on it, runtime checks on a native $$native build"; \
		CHECK_IMAGE_STATIC_ONLY=1 tools/check-agent-image.sh harbormaster-agent:$(VERSION) $(VERSION) && \
		docker build -q -f Dockerfile.agent --platform linux/$$native --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t harbormaster-agent:$(VERSION)-check . >/dev/null && \
		tools/check-agent-image.sh harbormaster-agent:$(VERSION)-check $(VERSION); \
	fi

# release runs its prerequisites in order (do not use make -j). The build step generates the web app,
# so restore the tracked placeholder afterwards: git checkout -- internal/web/dist/index.html
release: lint test vulncheck build image check-image scanner-image check-scanner-image mcp-image check-mcp-image agent-image check-agent-image
	@echo "image: harbormaster:$(VERSION)"
	@echo "scanner image: harbormaster-scanner:$(VERSION)"
	@echo "mcp image: harbormaster-mcp:$(VERSION)"
	@echo "agent image: harbormaster-agent:$(VERSION)"
	bin/harbormaster version

# staticcheck runs the pinned analyser with staticcheck.conf (its defaults minus ST1005). A finding that is
# intended carries a //lint:ignore with the reason, so the run stays at zero. Needs network access the first time.
staticcheck:
	go run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...

# vulncheck scans the call graph of every package against the Go vulnerability database (needs network access).
vulncheck:
	tools/vulncheck_test.sh
	tools/vulncheck.sh

# release-check refuses an untagged HEAD and a -dirty VERSION.
release-check:
	@if [ -z "$$(git tag --points-at HEAD)" ]; then echo "release-check: HEAD is not tagged" >&2; exit 1; fi
	@case "$(VERSION)" in *-dirty) echo "release-check: VERSION $(VERSION) is dirty; commit or stash changes" >&2; exit 1;; esac

# plan 06
icons:
	node web/scripts/render-icons.mjs

check-notices:
	tools/check-notices.sh

# plan 06
# soak runs the rate-limit / back-off soak tests at target estate scale, and the split-service soaks (three pollers, cycle
# time, focus call rates): about 35 minutes. Needs HM_TEST_DATABASE_URL; see 'make test-db'.
soak:
	@if [ -z "$$HM_TEST_DATABASE_URL" ]; then \
		echo "make soak: HM_TEST_DATABASE_URL is not set; run 'make test-db' and export the URL it prints" >&2; \
		exit 2; \
	fi
	HM_SOAK=1 go test -count=1 -tags soak -run TestSoak -timeout 60m -v ./internal/poller

# Floci harness (tools/floci): a local AWS emulator plus Postgres, so Harbormaster's real AWS code path is checked
# against an ECS estate. Every script sources tools/floci/env.sh, which refuses (exit 2) any non-local endpoint.
# Typical run: make floci-up floci-seed floci-check floci-down
FLOCI_COMPOSE := docker compose -f tools/floci/docker-compose.yml

floci-selfcheck:
	tools/floci/env_test.sh

floci-up:
	tools/floci/env.sh >/dev/null
	$(FLOCI_COMPOSE) up -d --wait

floci-seed:
	tools/floci/seed.sh

# floci-serve prepares the database, then runs the server in the foreground; run tools/floci/connect.sh from another shell.
floci-serve:
	tools/floci/prepare.sh
	tools/floci/serve.sh

# floci-check builds the binary, prepares the database and runs the Playwright floci suite (its webServer starts the
# server and its setup project runs connect.sh). Set HM_E2E_SCREENSHOT_DIR to keep a screenshot per route, width and theme.
floci-check:
	tools/floci/env.sh >/dev/null
	@if ! git diff --quiet -- internal/web/dist/index.html; then \
		echo "make floci-check: internal/web/dist/index.html has local edits; commit or stash them (the build overwrites the file and this target restores it)" >&2; \
		exit 2; \
	fi
	$(MAKE) build
	git checkout -- internal/web/dist/index.html
	tools/floci/prepare.sh
	cd web && npx playwright test -c playwright.floci.config.ts

# floci-mcp-check checks access tokens, OAuth discovery and the MCP gateway against floci, in two steps that run one after the
# other on the same port (HM_FLOCI_PORT, default 8491; the plain floci suite keeps 8490): first the Playwright tokens config
# (its webServer starts tools/floci/serve-tokens.sh, i.e. HM_API_TOKENS and HM_OAUTH on, and its setup project runs
# connect.sh), which stops the server when it ends; then tools/floci/mcp-e2e.sh, which finds nothing listening, starts
# serve-tokens.sh and bin/harbormaster-mcp (HM_FLOCI_MCP_PORT, default 8495) itself, runs connect.sh and stops both on exit.
# Do not run it next to floci-serve or floci-check: all of them share one Postgres. Needs make floci-up floci-seed first.
floci-mcp-check:
	tools/floci/env.sh >/dev/null
	@if ! git diff --quiet -- internal/web/dist/index.html; then \
		echo "make floci-mcp-check: internal/web/dist/index.html has local edits; commit or stash them (the build overwrites the file and this target restores it)" >&2; \
		exit 2; \
	fi
	$(MAKE) build
	git checkout -- internal/web/dist/index.html
	tools/floci/prepare.sh
	cd web && npx playwright test -c playwright.floci-tokens.config.ts
	tools/floci/mcp-e2e.sh

# floci-sanity drives the write and core-feature paths (restart, scale, deploy, off-hours, permissions, admin, ...) through
# the API of a running server (make floci-serve) and verifies each change in floci with the aws CLI.
floci-sanity:
	tools/floci/sanity.sh

floci-down:
	$(FLOCI_COMPOSE) down -v --remove-orphans
	rm -f tools/floci/.admin-password
	rm -rf web/.auth-floci
