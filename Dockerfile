# syntax=docker/dockerfile:1
# The browser module image: the Go main process and the Python worker in one image. The hub runs the final stage as
# the module's main container (ENTRYPOINT /app/main) and starts every worker from the same image with the manifest's
# workers.browser.command (/app/worker), so a worker always runs the module's deployed image.
#
# ---------------------------------------------------------------------------------------------------------------
# Worker stages (owned by the worker). Both engines have their stages here; the image carries the one the `worker`
# stage's FROM names, and only that one is built:
#   camoufox    Camoufox (Firefox-based), the primary engine; Linux arm64 and amd64 builds.
#   patchright  Google Chrome stable + Patchright on amd64; Playwright's Chromium on arm64 (Chrome has no
#               Linux arm64 build), for tests on arm64 hosts only.
# This file, the one the hub builds, ships Camoufox. Dockerfile.patchright is this file with the `worker` stage on
# engine-patchright, for comparisons on a developer's machine (the hub never builds it); a test keeps the two equal
# in every other instruction. A FROM names its image literally: the hub's deployer refuses one through a variable.
# Targets: `worker` (runtime base of the module image), `worker-test` (runs the worker's test suite), and the module
# image itself, the last stage and the default target.
# Downloads (Python packages, browser builds) sit in their own stages, apart from the apt layers.
# ---------------------------------------------------------------------------------------------------------------

FROM python:3.14-slim-trixie@sha256:f184ac0582d6fbb935f7398493e0e2dc0a378afb0ee0ce9fe9cf42529e419f76 AS py-base
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 PIP_DISABLE_PIP_VERSION_CHECK=1 \
    DO_NOT_TRACK=1 CAMOUCAT_TELEMETRY=0 CAMOUFOX_TELEMETRY=0
RUN python -m venv /app/venv
ENV PATH=/app/venv/bin:$PATH

FROM py-base AS camoufox-download
COPY worker/requirements/base.in worker/requirements/camoufox.lock /tmp/req/
RUN pip install --no-cache-dir --only-binary=:all: --require-hashes --no-deps -r /tmp/req/camoufox.lock
# The browser build the pinned camoucat names (camoucat_pin/browser-pin.json), checked against its published
# SHA-256, plus the fpgen model camoucore pins (it lands in the fpgen package), then moved to a fixed path.
RUN mkdir -p /tmp/fetch && HOME=/tmp/fetch XDG_CACHE_HOME=/tmp/fetch/cache python -m camoucat fetch \
    && bin=$(find /tmp/fetch/cache -name camoucat-bin -type f | head -n 1) && test -n "$bin" \
    && mv "$(dirname "$bin")" /opt/camoufox && rm -rf /tmp/fetch \
    && ls /app/venv/lib/python3.14/site-packages/fpgen/data | grep -q .
# The bundle carries fonts for three operating systems (2.1 GB); keep only the groups the identity's OS reads.
ARG BROWSER_OS=linux
RUN python -c "import json, shutil, sys; \
os_key = {'linux': 'lin', 'windows': 'win', 'macos': 'mac'}[sys.argv[1]]; \
fonts = '/opt/camoufox/fonts'; groups = json.load(open(fonts + '/groups.json')); \
keep = set(groups['readBy'][os_key]); \
[shutil.rmtree(fonts + '/' + g) for g in groups['groups'] if g not in keep]" "$BROWSER_OS" \
    && du -sh /opt/camoufox /opt/camoufox/fonts

FROM py-base AS patchright-download
ARG TARGETARCH
ARG CHROME_VERSION=159.0.8154.112
ARG CHROME_SHA256=41145cd1d7b45a1e6138cb5dd57af3ceadd500693c011638c9befc8be8cede84
COPY worker/requirements/base.in worker/requirements/patchright.lock /tmp/req/
RUN pip install --no-cache-dir --only-binary=:all: --require-hashes --no-deps -r /tmp/req/patchright.lock
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright
RUN mkdir -p /opt/ms-playwright /opt/chrome-dl && if [ "$TARGETARCH" = "amd64" ]; then \
      python -c "import urllib.request,sys; urllib.request.urlretrieve(sys.argv[1], '/opt/chrome-dl/chrome.deb')" \
        "https://dl.google.com/linux/chrome/deb/pool/main/g/google-chrome-stable/google-chrome-stable_${CHROME_VERSION}-1_amd64.deb" \
      && echo "${CHROME_SHA256}  /opt/chrome-dl/chrome.deb" | sha256sum -c -; \
    else \
      patchright install chromium; \
    fi

FROM py-base AS worker-base
ENV DEBIAN_FRONTEND=noninteractive
# Xvfb with XKB data (without them the keyboard map does not compile), the XCB libraries the frame grabber
# uses, a real font set, Polish locale data and the Warsaw timezone.
RUN apt-get update && apt-get install -y --no-install-recommends \
      xvfb xkb-data x11-xkb-utils libxcb1 libxcb-shm0 libxcb-randr0 libxcb-xfixes0 libxtst6 \
      fontconfig fonts-dejavu-core fonts-liberation fonts-noto-core fonts-noto-color-emoji \
      tzdata locales ca-certificates \
    && sed -i 's/^# *pl_PL.UTF-8/pl_PL.UTF-8/; s/^# *en_US.UTF-8/en_US.UTF-8/' /etc/locale.gen && locale-gen \
    && ln -sf /usr/share/zoneinfo/Europe/Warsaw /etc/localtime && echo Europe/Warsaw > /etc/timezone \
    && fc-cache -f && rm -rf /var/lib/apt/lists/*
ENV LANG=pl_PL.UTF-8 LC_ALL=pl_PL.UTF-8 TZ=Europe/Warsaw
RUN groupadd -g 65532 nonroot && useradd -u 65532 -g 65532 -d /work/home -M -s /usr/sbin/nologin nonroot

FROM worker-base AS engine-camoufox
# Firefox's runtime libraries, and Mesa for WebGL on the CPU (llvmpipe).
RUN apt-get update && apt-get install -y --no-install-recommends \
      libgtk-3-0t64 libasound2t64 libdbus-glib-1-2 libx11-xcb1 libxt6t64 libpci3 \
      libgl1 libegl1 libgl1-mesa-dri libglx-mesa0 libgbm1 \
    && rm -rf /var/lib/apt/lists/*
COPY --from=camoufox-download /app/venv /app/venv
COPY --from=camoufox-download /opt/camoufox /opt/camoufox
# The bundled fonts get a font cache now, so a launch does not scan them.
RUN if [ -d /opt/camoufox/fonts ]; then fc-cache -f /opt/camoufox/fonts; fi && /opt/camoufox/camoucat-bin --version
ARG BROWSER_OS=linux
ENV BROWSER_ENGINE=camoufox BROWSER_OS=${BROWSER_OS} CAMOUCAT_EXECUTABLE_PATH=/opt/camoufox/camoucat-bin
# One real launch at build time, as the runtime user under Xvfb, bakes what every launch would otherwise redo: the
# host-GPU probe (a second full Firefox, ~5.5 s on the server) and Camoufox's font caches. Read-only at run time.
COPY worker/scripts/bake_camoufox.py /opt/worker-bake/bake_camoufox.py
RUN chown -R 65532:65532 /opt/worker-bake
USER 65532:65532
RUN TMPDIR=/tmp python /opt/worker-bake/bake_camoufox.py /opt/worker-bake
USER root
RUN chown -R root:root /opt/worker-bake && chmod -R a+rX,go-w /opt/worker-bake \
    && python -c "import json; d = json.load(open('/opt/worker-bake/host-gpu.json')); assert d['probed'], d; print(d)"

FROM worker-base AS engine-patchright
COPY --from=patchright-download /app/venv /app/venv
COPY --from=patchright-download /opt/ms-playwright /opt/ms-playwright
COPY --from=patchright-download /opt/chrome-dl /opt/chrome-dl
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright
RUN if [ -f /opt/chrome-dl/chrome.deb ]; then \
      apt-get update && apt-get install -y --no-install-recommends /opt/chrome-dl/chrome.deb \
      && /opt/google/chrome/chrome --version; \
    else \
      patchright install-deps chromium; \
    fi && rm -rf /opt/chrome-dl /var/lib/apt/lists/*
ENV BROWSER_ENGINE=patchright

# The engine the image ships: switching it is this one line (engine-camoufox or engine-patchright).
FROM engine-camoufox AS worker
COPY worker/browser_worker /app/venv/lib/python3.14/site-packages/browser_worker
RUN python -m compileall -q /app/venv/lib/python3.14/site-packages
COPY --chmod=0755 worker/bin/worker /app/worker
# Camoufox's enterprise policies, read beside its binary: no printing (a page could open the print dialog over
# itself), no developer tools, no about:config, no file:// pages. Pages cannot see them. Chrome does not read them.
COPY worker/policies/firefox.json /opt/camoufox/distribution/policies.json
# Everything writable lives under /work (tmpfs), /tmp and /dev/shm, all noexec in the hub's box: the root file
# system stays read-only. The worker sets HOME, the XDG dirs and TMPDIR under /work itself (the box sets no HOME).
USER 65532:65532
WORKDIR /work

FROM worker AS worker-test
USER root
COPY worker/requirements/test.lock /tmp/req/
RUN pip install --no-cache-dir --only-binary=:all: --require-hashes --no-deps -r /tmp/req/test.lock \
    && rm -rf /tmp/req
COPY worker/pyproject.toml /app/test/pyproject.toml
COPY worker/tests /app/test/tests
RUN python -m compileall -q /app/venv/lib/python3.14/site-packages /app/test
USER 65532:65532
WORKDIR /app/test
ENTRYPOINT ["/app/venv/bin/python", "-m", "pytest"]

# ---------------------------------------------------------------------------------------------------------------
# Main process stages (owned by main). Dependencies of main are vendored: the hub's deployer builds without secrets,
# so the Go build fetches nothing.
# ---------------------------------------------------------------------------------------------------------------
FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS main-build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=vendor
WORKDIR /src
COPY go.mod go.sum ./
COPY vendor/ vendor/
# manifest.go embeds hub-module.yaml: main says the manifest's version.
COPY manifest.go hub-module.yaml ./
COPY cmd/ cmd/
COPY internal/ internal/
RUN go build -trimpath -ldflags="-s -w" -o /out/browser ./cmd/browser

# ---- the module image (the last stage, the default target): the worker's runtime with main as its entrypoint ----
FROM worker AS module
COPY --from=main-build /out/browser /app/main
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/app/main"]
