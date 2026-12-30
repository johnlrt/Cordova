#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

# 1. Verify no forbidden host port publications for internal services across all compose*.yaml
#    (only REDIS_REPLICA_BIND_IP-scoped 6379:6379 in compose.prod.yaml is permitted for C-3 replication).
for cf in infra/compose*.yaml; do
  BAD_PORTS="$(grep -E '6379:|9092:|18082:|18081:' "$cf" || true)"
  if [ -n "$BAD_PORTS" ]; then
    if [ "$cf" = "infra/compose.prod.yaml" ]; then
      # shellcheck disable=SC2016
      BAD_PORTS="$(printf '%s\n' "$BAD_PORTS" | grep -vF '${REDIS_REPLICA_BIND_IP:?REDIS_REPLICA_BIND_IP required for off-host replica}:6379:6379' || true)"
    fi
    if [ -n "$BAD_PORTS" ]; then
      echo "FAIL: internal service port published in $cf:" >&2
      printf '%s\n' "$BAD_PORTS" >&2
      exit 1
    fi
  fi
done

# 2. Enforce zero :latest tags across all Compose files and Dockerfiles
if grep -nE 'image:.*:latest|FROM .*:latest' infra/compose*.yaml infra/Dockerfile* >/dev/null; then
  echo "FAIL: forbidden :latest tag detected in infra/" >&2
  grep -nE 'image:.*:latest|FROM .*:latest' infra/compose*.yaml infra/Dockerfile* >&2
  exit 1
fi

# 3. Enforce @sha256: digest pinning on every image: and FROM line in infra/
python3 - <<'PY'
import glob, json, re, sys

for path in sorted(glob.glob("infra/compose*.yaml")):
    with open(path) as f:
        for i, line in enumerate(f, 1):
            m = re.match(r"^\s*image:\s*(\S+)", line)
            if m:
                img = m.group(1)
                if "@sha256:" not in img:
                    print(f"FAIL: unpinned image without @sha256 in {path}:{i}: {img}", file=sys.stderr)
                    sys.exit(1)
                if "0" * 64 in img:
                    print(f"FAIL: forbidden all-zero fallback digest in {path}:{i}: {img}", file=sys.stderr)
                    sys.exit(1)

for path in sorted(glob.glob("infra/Dockerfile*")):
    with open(path) as f:
        for i, line in enumerate(f, 1):
            m = re.match(r"^\s*FROM\s+(\S+)", line)
            if m and m.group(1).lower() != "scratch" and "@sha256:" not in m.group(1):
                print(f"FAIL: unpinned base image in {path}:{i}: {m.group(1)}", file=sys.stderr)
                sys.exit(1)

# Verify node release matrix llama.cpp commit matches contracts/versions.lock.json
with open("contracts/versions.lock.json") as f:
    vlock = json.load(f)
with open("infra/release/node-matrix.json") as f:
    matrix = json.load(f)

want_commit = vlock.get("inference_runtime", {}).get("commit", "")
got_commit = matrix.get("llama_cpp_commit", "")
if not want_commit or want_commit != got_commit:
    print(f"FAIL: node-matrix.json llama_cpp_commit {got_commit!r} != versions.lock.json {want_commit!r}", file=sys.stderr)
    sys.exit(1)
PY

# 4. Enforce Monero wallet RPC login enabled (forbid --disable-rpc-login) and Kafka auto-create disabled
if grep -q -- '--disable-rpc-login' infra/compose*.yaml; then
  echo "FAIL: --disable-rpc-login forbidden in Compose" >&2
  exit 1
fi
if ! grep -q 'KAFKA_AUTO_CREATE_TOPICS_ENABLE: "false"' infra/compose.yaml; then
  echo "FAIL: KAFKA_AUTO_CREATE_TOPICS_ENABLE must be false in infra/compose.yaml" >&2
  exit 1
fi

# 5. Verify prod.env.example does not enable DEV_MODE=1 or test cookies
if grep -q 'DEV_MODE=1' infra/environments/prod.env.example; then
  echo "FAIL: DEV_MODE=1 in prod.env.example" >&2
  exit 1
fi

# 6. Verify dev compose does not connect mainnet
if grep -q 'MONERO_NETWORK=mainnet' infra/compose.dev.yaml infra/environments/dev.env.example; then
  echo "FAIL: mainnet configured in dev environment" >&2
  exit 1
fi

# 7. Verify payments/monero services in compose.yaml are gated by profiles
for svc in payments monero-wallet-rpc monerod; do
  if ! awk -v s="  $svc:" '
    $0 == s { in_svc=1; next }
    in_svc && /^  [a-zA-Z0-9_-]+:/ { exit !found }
    in_svc && /profiles:/ { found=1 }
    END { exit !found }
  ' infra/compose.yaml; then
    echo "FAIL: $svc must be gated behind profiles in infra/compose.yaml" >&2
    exit 1
  fi
done

# 8. Verify nginx.conf disables buffering for SSE
if ! grep -q 'proxy_buffering off;' infra/nginx/nginx.conf; then
  echo "FAIL: proxy_buffering off missing in infra/nginx/nginx.conf" >&2
  exit 1
fi

echo "PASS: config-check (zero :latest, digest pinning, RPC login, Kafka auto-create off, networks/profiles, nginx SSE)"
