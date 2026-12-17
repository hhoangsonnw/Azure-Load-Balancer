.PHONY: fmt vet test test-integration trace check lab lab-down ui

fmt:
	@files=$$(gofmt -l .) || exit 1; \
	if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi

vet:
	go vet ./...

test:
	go test ./...
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_runs.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb50.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb52.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb52_adversarial.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb24.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb25.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb25_adversarial.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb25_report.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb26.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb26_pilot.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb26_report.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb26_adversarial.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb27.py
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_pb27_report.py

test-integration:
	go test -tags integration -count=1 -run TestStoppedWorkerExcluded -v .

trace:
	python3 scripts/check_trace.py
	python3 scripts/test_check_trace.py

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
