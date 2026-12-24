#!/usr/bin/env bash
# Runs the worker's test suite in its image, in the box the hub gives a worker: read-only root, noexec tmpfs for
# /work, /tmp and /dev/shm, no HOME, uid 65532, no capabilities. Everything sits on an internal network of its own
# (no internet). The fixture sites live in a second container: the navigation guard refuses loopback and the
# worker's own addresses, so they cannot live in the test container.
# Usage: worker/scripts/run-tests.sh <worker-test image> [pytest args...]
set -euo pipefail
IMAGE="${1:-brm-worker:camoufox-test}"
shift || true
NET=brm-p4-testnet
SUBNET=10.250.73.0/24
IP=10.250.73.10
PAGES_IP=10.250.73.11
PAGES="brm-p4-pages-$$"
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
# a.test and the others are the pages container; mainhost.test and mainalias.test are this one (a fake main runs
# here); linklocal.test is the cloud metadata address.
docker run --rm --name "brm-p4-tests-$$" --network "$NET" --ip "$IP" \
  --add-host "a.test:$PAGES_IP" --add-host "www.a.test:$PAGES_IP" --add-host "b.test:$PAGES_IP" \
  --add-host "mainhost.test:$IP" --add-host "mainalias.test:$IP" --add-host "linklocal.test:169.254.169.254" \
  -e "WORKER_TEST_PAGES=http://$PAGES_IP:8081" \
  --read-only --tmpfs /work:rw,noexec,nosuid,size=2g,uid=65532,gid=65532 --tmpfs /tmp:rw,noexec,nosuid,size=64m \
  --shm-size 512m --cap-drop ALL --security-opt no-new-privileges \
  --memory 2500m --cpus 2 --pids-limit 1024 -e HOME=/ -e TMPDIR=/work \
  "$IMAGE" -q -s -p no:cacheprovider "$@"
