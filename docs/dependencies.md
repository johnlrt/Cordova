# Cordova Dependency & Native Boundary Inventory

## 1. Authoritative Version & Digest Lock

All language toolchains, OCI base/runtime images, and `llama.cpp` revision pins live in [`contracts/versions.lock.json`](file:///home/antigravity/johnlrt/deliciouscow/contracts/versions.lock.json):

- **Go:** `1.27.3` (`golang:1.27.3-alpine@sha256:fa3d596898d9f126af7c01d14ee7597bab3f39cccf392ef36b69fe77cd681f18`)
- **Rust:** `1.93.0` (`rust:1.93.0-alpine@sha256:69d7b9d9aeaf108a1419d9a7fcf7860dcc043e9dbd1ab7ce88e44228774d99e9`)
- **Node.js:** `24.12.0` (`node:24.12.0-alpine@sha256:c921b97d4b74f51744057454b306b418cf693865e73b8100559189605f6955b8`)
- **Python:** `3.12.16` (stdlib-only contract generator & schema checker)
- **Redis:** `redis:7.4.2-alpine@sha256:02419de7eddf55aa5bcf49efb74e88fa8d931b4d77c07eff8a6b2144472b6952`
- **Apache Kafka (KRaft):** `apache/kafka:4.0.0@sha256:3f7b939115cd4872e9cee9369d80bd69712fde55f9902f46d793f64848dedc75`
- **Nginx:** `nginx:1.27.4-alpine@sha256:4ff102c5d78d254a6f0da062b3cf39eaf07f01eec0927fd21e219d0af8bc0591`
- **Prometheus & Alertmanager:** `prom/prometheus:v3.2.1@sha256:6927e091...`, `prom/alertmanager:v0.28.1@sha256:27c475db...`
- **Backup (`restic`):** `restic/restic:0.17.3@sha256:8f5a62b422a2cb1277ea0dd6e826fe1acf649e5b9f02d60e5268d5fd1976255a`
- **Monero (`v0.18.3.4`):** `simple-monero-wallet-rpc@sha256:b139e87d...`, `simple-monerod@sha256:d0e5c768...`
- **Inference Engine (`llama.cpp`):** commit `5dbb191752a217f1269217fbaa3cb71b811da5d8`

## 2. Rust Safety & Native Subprocess Boundary

- All 8 application Rust crates under `node/crates/` enforce `#![forbid(unsafe_code)]`.
- Native C/C++ inference (`llama.cpp`) runs strictly in an isolated child subprocess (`llama-server`), never linked via FFI into Rust or Go.
- Logical slot caches are cleared via `POST /slots/{id}?action=erase`; GPU VRAM/host allocator physical zeroization outside `llama.cpp` logical slot clearing cannot be cryptographically guaranteed by software alone and is explicitly disclosed.

## 3. Supply-Chain & Security Audit Gates

Blocking checks across [`.github/workflows/ci.yml`](file:///home/antigravity/johnlrt/deliciouscow/.github/workflows/ci.yml), [`audit.yml`](file:///home/antigravity/johnlrt/deliciouscow/.github/workflows/audit.yml), and [`images.yml`](file:///home/antigravity/johnlrt/deliciouscow/.github/workflows/images.yml):
- Go: `gofmt`, `go vet`, `gosec`, `govulncheck ./...`
- Rust: `cargo fmt --check`, `cargo clippy --workspace --all-targets -- -D warnings`, `cargo audit --locked`
- Frontend: `svelte-check`, `eslint`, `npm audit --audit-level=high` (`0 vulnerabilities` verified locally)
- Infra & OCI: `config-check` (zero `:latest`, `@sha256:` pinning), `shellcheck`, `hadolint`, `actionlint`, Syft CycloneDX SBOM, Trivy FS/image HIGH/CRITICAL blocking scan, and Cosign signing.
