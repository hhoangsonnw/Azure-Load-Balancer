.PHONY: fmt vet test test-integration trace check lab

fmt:
	@files=$$(gofmt -l .) || exit 1; \
	if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi

vet:
	go vet ./...

test:
	go test ./...
	PYTHONDONTWRITEBYTECODE=1 python3 experiments/analysis/test_runs.py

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
	@echo 'make lab: not implemented yet (PB-06, PB-31)'
	@exit 1
