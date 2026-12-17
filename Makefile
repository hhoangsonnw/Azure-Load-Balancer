.PHONY: fmt vet build-rust test test-integration test-ui trace check lab lab-down ui

fmt:
	@files=$$(gofmt -l .) || exit 1; \
	if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi
	cargo fmt --manifest-path rust/Cargo.toml -- --check

vet:
	go vet ./...
	cargo clippy --manifest-path rust/Cargo.toml --all-targets -- -D warnings

build-rust:
	cargo build --release --manifest-path rust/Cargo.toml

test: build-rust
	go test ./...
	cargo test --release --manifest-path rust/Cargo.toml

test-integration:
	go test -tags integration -count=1 -run TestStoppedWorkerExcluded -v .

test-ui:
	npm --prefix ui test
	npm --prefix ui run build

trace: build-rust
	rust/target/release/check-trace
	cargo test --release --manifest-path rust/Cargo.toml --test check_trace

check:
	@$(MAKE) --no-print-directory fmt
	@$(MAKE) --no-print-directory vet
	@$(MAKE) --no-print-directory test
	@$(MAKE) --no-print-directory trace

lab:
	ASSIGNMENT_LOG=true bash -c 'source experiments/lab-lock.sh && hold_lab "make lab" docker compose -f deploy/compose.yaml --profile monitoring up -d --build'
	@echo 'proxy http://127.0.0.1:18080  Prometheus http://127.0.0.1:19090  Grafana http://127.0.0.1:13000'

lab-down:
	bash -c 'source experiments/lab-lock.sh && hold_lab "make lab-down" docker compose -f deploy/compose.yaml --profile monitoring down --remove-orphans'

ui:
	bash -c 'source experiments/lab-lock.sh && hold_lab "lab UI build" bash -c "$$1"' _ 'mkdir -p .labui/bin && printf "%s\n" "*" > .labui/.gitignore && npm --prefix ui ci && npm --prefix ui run build && go build -o .labui/bin/labui ./cmd/labui'
	.labui/bin/labui
