# Cordova Node Release Matrix & Signing Runbook

## 1. Supported Release Targets

Defined canonically in [`infra/release/node-matrix.json`](file:///home/antigravity/johnlrt/deliciouscow/infra/release/node-matrix.json) and executed via [`.github/workflows/node-release.yml`](file:///home/antigravity/johnlrt/deliciouscow/.github/workflows/node-release.yml):

| Target Triple | OS / Arch | Runner | Bundled Binaries | GPU Policy |
| --- | --- | --- | --- | --- |
| `x86_64-unknown-linux-musl` | Linux x86_64 | `ubuntu-24.04` | `cordova-node` + `llama-server` | CPU verified baseline; CUDA/Vulkan labeled `experimental` unless GPU runner tested |
| `aarch64-unknown-linux-gnu` | Linux ARM64 | `ubuntu-24.04-arm` | `cordova-node` + `llama-server` | Native ARM64 smoke required |
| `x86_64-pc-windows-msvc` | Windows x86_64 | `windows-2022` | `cordova-node.exe` + `llama-server.exe` + DLLs | Windows 11 smoke + Task Scheduler install; Authenticode for public GA |
| `x86_64-apple-darwin` | macOS Intel | `macos-14` | `cordova-node` + `llama-server` | Intel macOS smoke; codesign/notarization for public GA |
| `aarch64-apple-darwin` | Apple Silicon | `macos-14` | `cordova-node` + `llama-server` | Apple Silicon native smoke + `launchd`; Metal supported where runner verified |

## 2. Pinned Inference Runtime & Manifest Schema

- **Bundled `llama.cpp` Commit:** `5dbb191752a217f1269217fbaa3cb71b811da5d8` (must match [`contracts/versions.lock.json`](file:///home/antigravity/johnlrt/deliciouscow/contracts/versions.lock.json); enforced automatically by `make config-check`).
- **Release Manifest Schema:** [`infra/release/manifest.schema.json`](file:///home/antigravity/johnlrt/deliciouscow/infra/release/manifest.schema.json) validates `schema_version`, `version`, `git_sha`, `llama_cpp_commit`, `signing_key_fingerprint`, and per-target `archive_sha256` & `smoke_verified` flags.

## 3. Verification & Offline Checksum Signing

- Release checksums (`SHA256SUMS`) must be signed offline (`SHA256SUMS.sig`) using protected release keys or Cosign before public distribution.
- Node operators verify downloaded archives prior to execution using:
  - Linux / macOS: [`infra/release/verify-artifact.sh`](file:///home/antigravity/johnlrt/deliciouscow/infra/release/verify-artifact.sh)
  - Windows PowerShell: [`infra/release/verify-artifact.ps1`](file:///home/antigravity/johnlrt/deliciouscow/infra/release/verify-artifact.ps1)
- Never claim verified GPU/platform support for combinations not actually tested on matching runner hardware (`unavailable` stays explicitly marked until runner evidence exists).
