#!/usr/bin/env bash
# Smoke-test a server image with a synthetic signet: health check, /healthz and
# MCP tools/list over loopback-trust through docker exec, non-root, read-only
# /config. Uses throwaway named volumes, never a real signet or host path.
# Usage: packaging/server/smoke-test.sh IMAGE
set -euo pipefail
image=${1:?Usage: packaging/server/smoke-test.sh IMAGE}
run=mandalore-smoke-$$
cleanup() { docker rm -f "$run" >/dev/null 2>&1 || true; docker volume rm "$run-state" "$run-config" >/dev/null 2>&1 || true; }
trap cleanup EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

created=$(docker run --rm -v "$run-state:/state" "$image" signet create --to /state/signets/primary/signet.db --name Synthetic --device-label server)
signet_id=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["result"]["signet_id"])' "$created")

docker run --rm -i --user 0 -v "$run-config:/config" --entrypoint sh "$image" -c 'cat > /config/server.json' <<EOF
{"listen": "127.0.0.1:8730", "public_url": "http://127.0.0.1:8730", "state_dir": "/state/server",
 "owner": {"name": "Synthetic Owner"}, "auth": "loopback-trust", "local_scope": "read",
 "signets": [{"slug": "primary", "database": "/state/signets/primary/signet.db", "signet_id": "$signet_id"}]}
EOF

docker run -d --name "$run" --read-only --tmpfs /tmp -v "$run-config:/config:ro" -v "$run-state:/state" "$image" >/dev/null
for _ in $(seq 60); do
  health=$(docker inspect -f '{{.State.Health.Status}}' "$run")
  [[ "$health" == healthy ]] && break
  [[ "$(docker inspect -f '{{.State.Running}}' "$run")" == true ]] || { docker logs "$run" >&2; fail "container exited"; }
  sleep 1
done
[[ "$health" == healthy ]] || { docker logs "$run" >&2; fail "health check status $health"; }
echo "ok: HEALTHCHECK healthy"

health=$(docker exec "$run" curl -fsS http://127.0.0.1:8730/healthz)
[[ "$health" =~ ^(ok|warn|fail)$ ]] || fail "/healthz said $health"
echo "ok: /healthz answers $health"

tools=$(docker exec "$run" curl -fsS -X POST http://127.0.0.1:8730/mcp -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}')
python3 -c '
import json, sys
tools = json.loads(sys.argv[1])["result"]["tools"]
names = {t["name"] for t in tools}
assert {"search", "get", "memory_context"} <= names, names
writes = [t["name"] for t in tools if not (t.get("annotations") or {}).get("readOnlyHint")]
assert not writes and "memory_save" not in names, "read scope listed a write tool: %s" % writes
print("ok: tools/list over loopback-trust:", " ".join(sorted(names)))' "$tools"

uid=$(docker exec "$run" id -u)
[[ "$uid" != 0 ]] || fail "runs as root"
echo "ok: runs as uid $uid"
! docker exec "$run" touch /config/probe 2>/dev/null || fail "/config is writable"
docker exec "$run" touch /state/probe || fail "/state is not writable"
echo "ok: /config read-only, /state read-write"
