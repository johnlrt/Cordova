# Cordova Node Operator Setup & Privacy Disclosure

## 1. Privacy Notice (`privacy-v1`)

> Community nodes receive prompts in plaintext and can copy them. Cordova cannot technically prevent this on consumer hardware. Do not submit secrets or data you cannot disclose to the serving node. A small disclosed verification sample may also reach a second community node.

Operators receive this disclosure cleanly: node hardware cannot physically guarantee prompt secrecy to end users, and Cordova intentionally relies on owner-isolated subprocess hygiene (`llama.cpp` cache disabled, slot erasure after every finish/cancel/error, zero prompt logging) alongside RAM-only gateway handling.

## 2. Enrollment, Credentials & Configuration

1. Verify archive integrity via [`infra/release/verify-artifact.sh`](../infra/release/verify-artifact.sh) or [`verify-artifact.ps1`](../infra/release/verify-artifact.ps1).
2. Authenticate/enroll interactively via Web device flow:
   ```bash
   cordova-node login --server https://<gateway-origin> --name my-worker
   ```
   Credentials store in the platform OS keyring (`secret-service` on Linux, macOS Keychain, Windows Credential Manager) with chmod `0600` file fallback (`~/.config/cordova-node/config.json` on Linux, `~/Library/Application Support/cordova/config.json` on macOS, `%APPDATA%\cordova\config.json` on Windows).
3. Persist node defaults cleanly via:
   ```bash
   cordova-node config --model-dir ~/.local/share/cordova/models --max-disk-gib 40 --max-concurrency 2 --proxy socks5h://127.0.0.1:9050
   ```
   When `--proxy socks5h://...` is configured, all control WebSocket traffic and DNS resolution use the proxy fail-closed (`ATYP=0x03`, zero direct bypass fallback).

## 3. Running & User-Level Service Installation

- **Foreground debug run:**
  `cordova-node run --server https://<gateway-origin> --model-dir ... --foreground --log-level info`
- **Service setup (without root):** pass `--install-service` to `cordova-node login` or `cordova-node config`:
  - **Linux (`systemd --user`):** writes `~/.config/systemd/user/cordova-node.service` (enable with `systemctl --user enable --now cordova-node`).
  - **macOS (`launchd`):** writes `~/Library/LaunchAgents/io.cordova.node.plist`.
  - **Windows:** writes `cordova-node-task.xml` next to `config.json` for user-level Task Scheduler import.

## 4. Subprocess Isolation (`llama-server`)

`cordova-node` spawns `llama-server` on loopback `127.0.0.1:<port>` (`--llama-port`, default `8081`) with a fresh per-process secret passed via the `LLAMA_API_KEY` environment variable (not `--api-key` in argv), `--parallel`, `--slots`, `--cache-reuse 0`, `--no-webui`, and `--log-disable`, and sends `cache_prompt: false` on every request. When attaching to an existing loopback `llama-server` via `--llama-url`, supply `--llama-api-key` (or `CORDOVA_LLAMA_API_KEY`). Slots erase immediately after finish, cancel, or error; if slot cleanup fails, `cordova-node` terminates and respawns the runner process group and clears active leases.
