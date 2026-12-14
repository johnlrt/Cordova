# Cordova Node Operator Setup & Privacy Disclosure

## 1. Privacy Notice (`privacy-v1`)

> Community nodes receive prompts in plaintext and can copy them. Cordova cannot technically prevent this on consumer hardware. Do not submit secrets or data you cannot disclose to the serving node. A small disclosed verification sample may also reach a second community node.

Operators receive this disclosure cleanly: node hardware cannot physically guarantee prompt secrecy to end users, and Cordova intentionally relies on owner-isolated subprocess hygiene (`llama.cpp` cache disabled, slot erasure after every finish/cancel/error, zero prompt logging) alongside RAM-only gateway handling.

## 2. Enrollment, Credentials & Configuration

1. Verify archive integrity via [`infra/release/verify-artifact.sh`](file:///home/antigravity/johnlrt/deliciouscow/infra/release/verify-artifact.sh) or [`verify-artifact.ps1`](file:///home/antigravity/johnlrt/deliciouscow/infra/release/verify-artifact.ps1).
2. Authenticate/enroll interactively via Web device flow:
   ```bash
   cordova-node enroll --server https://<gateway-origin> --name my-worker
   ```
   Credentials store in the platform OS keyring (`secret-service` on Linux, macOS Keychain, Windows Credential Manager) with chmod `0600` file fallback (`~/.config/cordova-node` on Linux/macOS, `%APPDATA%\cordova-node` on Windows).
3. Persist node defaults cleanly via:
   ```bash
   cordova-node config --model-dir ~/.local/share/cordova/models --max-disk-gib 40 --max-concurrency 2 --proxy socks5h://127.0.0.1:9050
   ```
   When `--proxy socks5h://...` is configured, all control WebSocket traffic and DNS resolution use the proxy fail-closed (`ATYP=0x03`, zero direct bypass fallback).

## 3. Running & User-Level Service Installation

- **Foreground debug run:**
  `cordova-node run --server https://<gateway-origin> --model-dir ... --foreground --log-level info`
- **Service setup (without root):**
  - **Linux (`systemd --user`):** `cordova-node install-service` writes `~/.config/systemd/user/cordova-node.service` (enable with `systemctl --user enable --now cordova-node`).
  - **macOS (`launchd`):** installs `~/Library/LaunchAgents/io.cordova.node.plist`.
  - **Windows:** prints the `schtasks /Create` user-level background task command.

## 4. Subprocess Isolation (`llama-server`)

`cordova-node` spawns `llama-server` on an ephemeral `127.0.0.1:<port>` loopback port with a fresh per-process `--api-key`, `--cache-reuse 0`, `--no-webui`, and sends `cache_prompt: false` on every request. Slots erase immediately after finish, cancel, or error; if slot cleanup fails, `cordova-node` terminates and respawns the runner process group and clears active leases.
