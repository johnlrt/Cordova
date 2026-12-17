# deliciouscow — Cordova v1（M1 垂直切片）

一个用于运行大语言模型（LLM）的社区网络，提供兼容 OpenAI 的 API、以 piconero（XMR）计价的结算机制，以及基于 Go 的协调器、基于 Rust 的节点和基于 Svelte 5 的仪表盘。

## 仓库结构
- [`server/`](server/README.md) — Go 服务端（`cordova-server`）：身份验证（scrypt、TOTP、恢复码、CSRF、`__Host-cordova_session`）、API 密钥（`cvk_`）、节点设备码注册（device-code enrollment）与 Ed25519 JWT、C3 节点 WebSocket v1（`/api/node/ws`）、C4 仪表盘实时 WebSocket（`/api/live`）、OpenAI `/v1/models` 与 `/v1/chat/completions`（常规 + SSE 流式）、整数 piconero 账本（C5）、带原子快照的 `MemoryStore`（`RedisStore` 为 M2 预留桩）、`MockWallet`（C8）。
- [`node/`](node/README.md) — Rust 节点（`cordova-node`，`#![forbid(unsafe_code)]`）：`login`、`run`、`status`、`logout` 命令、C3 WebSocket、`MockBackend` 与 `LlamaServerBackend`。
- [`frontend/`](frontend/README.md) — Svelte 5 + SvelteKit 2（`adapter-static`）+ 严格模式 TypeScript：包含 `docs/plan/PLAN-front.md` 中的所有路由（`/`、`/login`、`/register`、`/recover`、`/dashboard/*`、`/docs/*`），静态构建产物输出至 `frontend/build/`（由服务端提供）。
- [`scripts/smoke-m1.sh`](scripts/smoke-m1.sh) — Go 服务端 + Rust `cordova-node` + Svelte 构建的端到端冒烟验证。
- [`mini/`](mini/README.md) — 早期的简化版 Node.js 原型。
- [`docs/plan/`](docs/plan/PLAN.md) 与 [`contracts/`](contracts/openapi.yaml) — 规范文档与接口契约。

## 本地演示版快速启动（Docker）

Go 服务端、Rust 节点和前端均在容器内构建。

### 环境要求
- **Linux / macOS：** Docker Engine（或 Docker Desktop）+ Docker Compose v2（`docker compose`）、`bash`。
- **Windows：** Docker Desktop（包含 Docker Compose v2）+ PowerShell 5.1 / PowerShell 7+（运行 `smoke` 时还会使用 Windows 10/11 内置的 `curl.exe`）。
- `127.0.0.1` 上的 `8443` 端口未被占用。

> 默认情况下，dev 配置会启动 `nginx`（HTTPS 监听 `https://localhost:8443`）、`server`、`tokenizer`、`ranker`、`event-publisher`、`projections`、`redis`、`kafka` 以及 `mock-node` 容器（`dev-mock-node`）。`monerod`、`monero-wallet-rpc` 和 `payments` 服务**不会启动**（`profiles: ["payments"]`），不会使用真实钱包或主网（mainnet）。
> 首次启动时会自动生成本地开发密钥（`.local/dev.env`）、自签名证书（`.local/certs/server.{crt,key}`）、演示账户（`devdemo` / `correcthorsebatterystaple`，含测试余额，其 API 密钥保存在 `.local/demo.env` 中），同时自动接入并启动 `mock-node`（模型 `cordova-tiny-chat` 会立即进入 `available` 状态）。

### Linux / macOS
```sh
./scripts/cordova-dev.sh up       # 准备 .local/、启动开发栈、接入 mock-node 并输出可直接运行的 SSE 命令（或：make dev-up）
./scripts/cordova-dev.sh status   # 查看服务状态，包括 mock-node（或：make dev-status）
./scripts/cordova-dev.sh logs     # 查看日志（或：make dev-logs）
./scripts/cordova-dev.sh smoke    # 端到端检查：UI、注册、dev 充值、API 密钥、mock-node、SSE（或：make dev-smoke）
./scripts/cordova-dev.sh down     # 停止服务，保留持久化卷和 .local/（或：make dev-down）
./scripts/cordova-dev.sh reset    # 彻底清理持久化卷和 .local/（需要输入 DELETE 确认；或：make dev-reset）
```

### Windows (PowerShell)
```powershell
.\scripts\cordova-dev.ps1 up
.\scripts\cordova-dev.ps1 status
.\scripts\cordova-dev.ps1 logs
.\scripts\cordova-dev.ps1 smoke
.\scripts\cordova-dev.ps1 down
.\scripts\cordova-dev.ps1 reset
```

执行 `up` 之后：
1. 在浏览器中打开 `https://localhost:8443`（确认信任自签名开发证书）—— 可以使用演示账户 `devdemo` / `correcthorsebatterystaple` 登录（或注册新账户），并在 `/dashboard/playground` 发送请求。
2. 或者直接运行 `up` 输出的 `curl` / `curl.exe` 命令，使用 `.local/demo.env` 中的 `DEMO_API_KEY` 请求 `https://127.0.0.1:8443/v1/chat/completions`，获取流式 SSE 响应（`data: [DONE]`）。

## 不使用 Docker 的本地检查与构建
```sh
make config-check  # 检查 compose 配置、profiles 和 nginx SSE
make test          # 运行 Go（-race）、Rust（fmt + clippy + test）和 Svelte（svelte-check + vitest）测试
make build         # 构建 server/bin/cordova-server、node/target/release/cordova-node 和 frontend/build
make smoke         # 在宿主机上运行端到端（E2E）冒烟测试（不使用 Docker）
```
