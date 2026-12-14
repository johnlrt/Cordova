#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

python3 - <<'PY'
import json, subprocess, sys

def load_cfg(extra_args):
    res = subprocess.run(
        ["docker", "compose", "-f", "infra/compose.yaml", *extra_args, "config", "--format", "json"],
        capture_output=True, text=True, check=False
    )
    if res.returncode != 0:
        print("FAIL: docker compose config failed:", res.stderr, file=sys.stderr)
        sys.exit(1)
    return json.loads(res.stdout)

# 1. Default profile check: payments/monero services disabled
default_cfg = load_cfg([])
default_svcs = default_cfg.get("services", {})
for gated in ["payments", "monero-wallet-rpc", "monerod"]:
    if gated in default_svcs:
        print(f"FAIL: gated service {gated} must not be active in default Compose profile", file=sys.stderr)
        sys.exit(1)

# 2. Full profile check: all internal networks & isolation invariants
full_cfg = load_cfg(["--profile", "payments", "--profile", "ops"])
services = full_cfg.get("services", {})
networks = full_cfg.get("networks", {})

for name, svc in services.items():
    ports = svc.get("ports", [])
    if name != "nginx" and ports:
        print(f"FAIL: service {name} publishes host ports in compose.yaml: {ports}", file=sys.stderr)
        sys.exit(1)

for net in ["tokenization", "data", "events", "wallet-rpc", "chain-rpc", "ops"]:
    nc = networks.get(net, {})
    if not nc.get("internal", False):
        print(f"FAIL: network {net} must be internal: true", file=sys.stderr)
        sys.exit(1)

server_nets = set(services.get("server", {}).get("networks", {}).keys())
if "wallet-rpc" in server_nets or "chain-rpc" in server_nets:
    print(f"FAIL: server must never attach to wallet-rpc/chain-rpc networks: {server_nets}", file=sys.stderr)
    sys.exit(1)

print("PASS: network-check (nginx-only ports, all backend networks internal:true, wallet isolated from server)")
PY
