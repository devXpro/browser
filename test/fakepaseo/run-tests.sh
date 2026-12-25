#!/usr/bin/env bash
# Runs the stand-in's tests in the module's worker-test image (it has the worker, Camoufox, Xvfb and pytest), in the
# hub's worker box, with this directory mounted read-only. The fixture pages run in a container of their own, as the
# worker's suite has them (worker/scripts/run-tests.sh): the navigation guard refuses loopback and own addresses.
# Usage: test/fakepaseo/run-tests.sh <worker-test image> [pytest args...]
set -euo pipefail
IMAGE="${1:-brm-browser:camoufox-worker-test}"
shift || true
HERE="$(cd "$(dirname "$0")" && pwd)"
NET=brm-fakepaseo-testnet
SUBNET=10.250.74.0/24
IP=10.250.74.10
PAGES_IP=10.250.74.11
PAGES="brm-fakepaseo-pages-$$"
cleanup() {
  docker rm -f "$PAGES" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker network inspect "$NET" >/dev/null 2>&1 || docker network create --internal --subnet "$SUBNET" "$NET" >/dev/null
docker run -d --name "$PAGES" --network "$NET" --ip "$PAGES_IP" \
  --read-only --tmpfs /tmp:rw,noexec,nosuid,size=16m --cap-drop ALL --security-opt no-new-privileges \
  --memory 256m --cpus 0.5 --pids-limit 128 \
  --entrypoint /app/venv/bin/python "$IMAGE" -I tests/tools/fake_main_cli.py --pages-only --port 8081 >/dev/null
for _ in $(seq 1 50); do docker logs "$PAGES" 2>/dev/null | grep -q '"pages"' && break; sleep 0.2; done
docker run --rm --name "brm-fakepaseo-tests-$$" --network "$NET" --ip "$IP" \
  --add-host "a.test:$PAGES_IP" --add-host "b.test:$PAGES_IP" \
  -e "WORKER_TEST_PAGES=http://$PAGES_IP:8081" \
  --read-only --tmpfs /work:rw,noexec,nosuid,size=2g,uid=65532,gid=65532 --tmpfs /tmp:rw,noexec,nosuid,size=64m \
  --shm-size 512m --cap-drop ALL --security-opt no-new-privileges \
  --memory 2500m --cpus 2 --pids-limit 1024 -e HOME=/work -e TMPDIR=/work \
  -v "$HERE":/app/fakepaseo:ro -w /app/fakepaseo \
  "$IMAGE" -c /app/fakepaseo/pyproject.toml -q -s "$@"
