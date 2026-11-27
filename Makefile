.PHONY: fmt vet test trace check lab

fmt:
	@files=$$(gofmt -l .) || exit 1; \
	if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi

vet:
	go vet ./...

test:
	go test ./...

trace:
	python3 scripts/check_trace.py

check:
	@$(MAKE) --no-print-directory fmt
	@$(MAKE) --no-print-directory vet
	@$(MAKE) --no-print-directory test
	@$(MAKE) --no-print-directory trace

lab:
	@echo 'make lab: not implemented yet (PB-06, PB-31)'
	@exit 1
