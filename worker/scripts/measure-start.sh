#!/usr/bin/env bash
# Times a real worker container: `docker run` -> the worker's `ready` at a fake main in another container, then
# browser.launch, one local page, a snapshot and profile.get. Runs on its own Docker network; touches no firewall.
# Usage: worker/scripts/measure-start.sh [test image tag]   (the image is the worker-test target)
set -euo pipefail
IMAGE="${1:-brm-worker:camoufox-test}"
# Host-side helpers run in a venv's Python (never the system one): PYTHON, else the repo's .venv.
PY="${PYTHON:-$(cd "$(dirname "$0")/../.." && pwd)/.venv/bin/python}"
NET=brm-p4-net
MAIN=brm-p4-fakemain
PAGES=brm-p4-pages
WORKER=brm-p4-worker
TOKEN=$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=')
WID="w-$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')"
cleanup() { docker rm -f "$MAIN" "$PAGES" "$WORKER" >/dev/null 2>&1 || true; docker network rm "$NET" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup
docker network create "$NET" >/dev/null
# The pages live in a container of their own: the navigation guard refuses main's own host.
docker run -d --name "$PAGES" --network "$NET" --entrypoint /app/venv/bin/python "$IMAGE" \
  tests/tools/fake_main_cli.py --pages-only --port 8081 >/dev/null
docker run -d --name "$MAIN" --network "$NET" --entrypoint /app/venv/bin/python "$IMAGE" \
  tests/tools/fake_main_cli.py --port 8080 --token "$TOKEN" --worker-id "$WID" --pages-base "http://$PAGES:8081" \
  --hold 4 >/dev/null
for _ in $(seq 1 50); do docker logs "$MAIN" 2>/dev/null | grep -q listening && break; sleep 0.2; done
start=$("$PY" -c 'import time; print(f"{time.time():.3f}")')
docker run -d --name "$WORKER" --network "$NET" \
  --read-only --tmpfs /work:rw,noexec,nosuid,size=2g,uid=65532,gid=65532 --tmpfs /tmp:rw,noexec,nosuid,size=64m \
  --shm-size 512m --cap-drop ALL --security-opt no-new-privileges --ipc private \
  --memory 2g --memory-swap 2g --cpus 1.5 --pids-limit 512 \
  -e HUB_MODULE_URL="http://$MAIN:8080" -e HUB_WORKER_ID="$WID" -e HUB_WORKER_TOKEN="$TOKEN" \
  -e HUB_MODULE_ID=browser -e HUB_WORKER_NAME=browser ${WORKER_EXTRA_ENV:-} \
  --entrypoint /app/worker "$IMAGE" >/dev/null
mem=""
for _ in $(seq 1 600); do
  if ! docker ps -q --filter "name=^${MAIN}$" | grep -q .; then break; fi
  if [ -z "$mem" ] && docker logs "$MAIN" 2>/dev/null | grep -q holding; then
    sleep 2
    mem=$(docker exec "$WORKER" sh -c 'echo "current=$(cat /sys/fs/cgroup/memory.current) peak=$(cat /sys/fs/cgroup/memory.peak 2>/dev/null) pids=$(cat /sys/fs/cgroup/pids.current 2>/dev/null) pids_peak=$(cat /sys/fs/cgroup/pids.peak 2>/dev/null)"; grep -E "^(anon|shmem|file) " /sys/fs/cgroup/memory.stat | tr "\n" " "' 2>/dev/null || echo "n/a")
  fi
  sleep 0.2
done
echo "docker run at $start"
docker logs "$MAIN" 2>&1 | "$PY" -c '
import json, sys
start = float(sys.argv[1])
for line in sys.stdin:
    try:
        d = json.loads(line)
    except ValueError:
        print(line.rstrip()); continue
    d["since_docker_run_ms"] = int((d["t"] - start) * 1000)
    print(json.dumps(d))
' "$start"
echo "--- worker log (tail)"
docker logs "$WORKER" 2>&1 | tail -n 15
echo "--- worker memory with the browser open on one local page (bytes, cgroup)"
echo "$mem"
