.PHONY: test build smoke test-edge network-check config-check contracts-gen contracts-check verify-foundations test-tokenizer-parity test-node-transport test-model-runner test-node-privacy dev-up dev-status dev-logs dev-smoke dev-down dev-reset

config-check:
	bash scripts/config-check.sh

contracts-gen:
	python3 scripts/contracts_gen.py --generate

contracts-check:
	bash scripts/contracts-check.sh

verify-foundations:
	bash scripts/verify-foundations.sh

test-tokenizer-parity:
	cd server && go test -race -v ./internal/tokenizer/... ./cmd/tokenizer/...

test-node-transport:
	cd node && cargo test --locked -p cordova-node-protocol -p cordova-node-credentials -p cordova-node-proxy -p cordova-node-hardware -p cordova-node-ws-client && cargo test --locked -p cordova-node --test node_privacy_and_transport test_node_ws_error_never_emits_complete_and_benchmark_and_drain

test-model-runner:
	cd node && cargo test --locked -p cordova-node-model-manager -p cordova-node-inference && cargo test --locked -p cordova-node --test llama_backend_integration

test-node-privacy:
	cd node && cargo test --locked -p cordova-node --test node_privacy_and_transport test_node_privacy_no_sentinel_written_to_disk_or_config

test: config-check contracts-check
	$(MAKE) -C server test
	go build -C server ./...
	cd node && cargo fmt --check && cargo clippy --workspace --all-targets -- -D warnings && cargo test --workspace --locked
	cd frontend && npm run check && npm run lint && npm test

build:
	$(MAKE) -C server build
	cd node && cargo build --release --locked -p cordova-node
	cd frontend && npm run build

smoke: build
	bash scripts/smoke-m1.sh

test-edge: build
	bash scripts/test-edge.sh

network-check:
	bash scripts/network-check.sh

dev-up:
	./scripts/cordova-dev.sh up

dev-status:
	./scripts/cordova-dev.sh status

dev-logs:
	./scripts/cordova-dev.sh logs

dev-smoke:
	./scripts/cordova-dev.sh smoke

dev-down:
	./scripts/cordova-dev.sh down

dev-reset:
	./scripts/cordova-dev.sh reset

.PHONY: test-node-routing test-ledger-recovery test-rank-fraud test-payment-faults test-payments-stagenet restore-drill test-product test-privacy load-pilot test-adversarial release-gate
test-node-routing:
	@bash scripts/test-node-routing.sh

test-ledger-recovery:
	@bash scripts/test-ledger-recovery.sh

test-rank-fraud:
	@bash scripts/test-rank-fraud.sh

test-payment-faults:
	@bash scripts/test-payment-faults.sh

test-payments-stagenet:
	@bash scripts/test-payments-stagenet.sh

restore-drill:
	@bash scripts/restore-drill.sh

test-product:
	@bash scripts/test-product.sh

test-privacy:
	@bash scripts/test-privacy.sh

load-pilot:
	@bash scripts/load-pilot.sh

test-adversarial:
	@bash scripts/test-adversarial.sh

release-gate:
	@bash scripts/release-gate.sh

