.PHONY: test lint vendor image worker-test e2e e2e-sites engine-e2e check check-stripped pins-age fakepaseo-test fakepaseo

# Bounded parallelism: the Mac is shared (briefs/RULES.md).
GOFLAGS ?= -p=4
export GOFLAGS

# The module image carries one engine. Dockerfile, the one the hub builds, ships camoufox (its worker stage names the
# engine); Dockerfile.patchright is the Chrome/Patchright variant for comparisons, never built by the hub. Should the
# shipped engine change, so does this map.
ENGINE ?= camoufox
IMAGE ?= brm-browser:$(ENGINE)
DOCKERFILE_camoufox := Dockerfile
DOCKERFILE_patchright := Dockerfile.patchright
DOCKERFILE = $(or $(DOCKERFILE_$(ENGINE)),$(error ENGINE must be camoufox or patchright))

# Unit and fake-based integration tests: no Docker, no network (fake hub, fake worker, fake Vault).
test:
	go test -race -p 4 ./...

# The e2e tests (build tag e2e) are linted too.
lint:
	golangci-lint run --concurrency 4 ./...
	golangci-lint run --concurrency 4 --build-tags e2e ./test/...

# Refresh vendor/ after a dependency change.
vendor:
	go mod tidy
	go mod vendor

# The module image: main and the worker, one engine. Workers run the same image (hub-module.yaml workers.browser).
image:
	docker build -f $(DOCKERFILE) -t $(IMAGE) .

# The worker's own suite, in its test image, in the hub's worker box.
worker-test:
	docker build -f $(DOCKERFILE) --target worker-test -t $(IMAGE)-worker-test .
	worker/scripts/run-tests.sh $(IMAGE)-worker-test

# The Camoufox Paseo stand-in for the fill bench (test/fakepaseo): its tests in the worker-test image, and a run from
# IMAGE on a Linux host (FAKEPASEO_DIR, FAKEPASEO_UID and FAKEPASEO_GID: test/fakepaseo/compose.yaml).
fakepaseo-test:
	docker build -f $(DOCKERFILE) --target worker-test -t $(IMAGE)-worker-test .
	test/fakepaseo/run-tests.sh $(IMAGE)-worker-test

fakepaseo:
	FAKEPASEO_IMAGE=$(IMAGE) docker compose -f test/fakepaseo/compose.yaml up

# The real main and real workers of IMAGE against the fake hub (internal/fakehub) on the local Docker: the scripted
# scenario on the fixture site (e2e), the no-login smoke on real sites (e2e-sites). SHOTS: a directory outside the
# repository for screenshots and live frames.
e2e:
	go test -tags e2e -count 1 -timeout 30m ./test/e2e -run TestScenario -v -image $(IMAGE) $(if $(SHOTS),-shots $(SHOTS))

e2e-sites:
	go test -tags e2e -count 1 -timeout 30m ./test/e2e -run TestSites -v -image $(IMAGE) $(if $(SHOTS),-shots $(SHOTS))

# Vault's fill engine through main's driver and the real worker of IMAGE (test/enginefill, build tag e2e): logins and
# sign-ups on local fixture pages, in the hub's worker box, on an internal network of the run's own.
engine-e2e:
	go test -tags e2e -count 1 -timeout 30m ./test/enginefill -run TestEngineFill -v -image $(IMAGE)

# The hub's full module check: static rules, docker build, a sandboxed run and the conformance suite.
# FAMILY_HUB is a family-hub checkout (a hub that knows workers, tunnel and requests passes the real manifest).
check:
	go -C $(FAMILY_HUB) run ./cmd/hubctl module check $(CURDIR)

# The same check on a copy whose manifest drops the fields a hub without the browser work does not know yet
# (workers, tunnel, requests): everything else of the module is checked by today's hub.
check-stripped:
	rm -rf /tmp/browser-check-stripped && mkdir -p /tmp/browser-check-stripped
	git archive HEAD | tar -x -C /tmp/browser-check-stripped
	cp -R vendor /tmp/browser-check-stripped/
	sed -e '/^requests:/d' -e '/^workers:/,/^    tmpfs:/d' -e '/^tunnel:/,/^  kill_switch:/d' hub-module.yaml \
		> /tmp/browser-check-stripped/hub-module.yaml
	go -C $(FAMILY_HUB) run ./cmd/hubctl module check /tmp/browser-check-stripped

# How old the pinned Chrome and Camoufox builds are; fails past 30 days (MAX_DAYS=n to change). No CI runs it: the
# release checklist does.
pins-age:
	@sh scripts/pins-age.sh
