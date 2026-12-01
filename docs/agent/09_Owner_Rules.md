# 09 Owner Rules

Standing rules from the project owner. Source: interview of 27 Nov 2026 (EV-03 to EV-13).
These outrank the blueprint (see CLAUDE.md ranking). Change only when the owner says so, with a new EV entry.

| ID | Rule | Source |
|---|---|---|
| OR-01 | Go module path is `github.com/hhoangsonnw/Azure-Load-Balancer` (owner answer to OQ-01). | EV-03, EV-19 |
| OR-02 | Dependencies: standard library first. Pre-approved: `github.com/prometheus/client_golang`. Any other module needs the owner's approval, recorded as an EV entry, before `go get`. Approving a module also approves the modules it requires (EV-44). | EV-04 |
| OR-03 | Git: one branch per PB item, commits on that branch only. The owner reviews first. Push or merge (to `main`, or pushing any branch) only when the owner says so in the session; no permission prompt backs this up (EV-44). | EV-05 |
| OR-04 | Azure: read-only commands (`az … list/show`, `terraform validate/plan`) are allowed. Anything that creates, changes or deletes Azure resources (`terraform apply/destroy`, `az … create/delete/update`) needs the owner's approval for each run. | EV-06 |
| OR-05 | Language: all files, code comments and commit messages in English. | EV-07 |
| OR-06 | Done rule: an item is done only when it adds or updates tests, and `go test ./...`, `go vet ./...` and `gofmt -l .` (empty output) all pass, plus its AC verify methods. Tests and Go checks apply when an item changes code; an item that changes only documents needs the trace check and a review. Historical exceptions: PB-01, PB-06, PB-12 (EV-44). | EV-08 |
| OR-07 | The GitHub repo is public from the start: never commit secrets, personal data, Terraform state or `*.tfvars`. | EV-09 |
| OR-08 | Go version: the latest stable release installed on the owner's Mac; read it with `go version` in PB-01 and pin it in `go.mod`. | EV-10 |
| OR-09 | Configuration: JSON files (`encoding/json`) plus command-line flags. No YAML. The `config_hash` is computed from the canonical JSON. Exception: the two Grafana provisioning files under `observability/grafana/`, named `.yaml` because Grafana reads no other name, with JSON syntax inside. | EV-11, EV-111 |
| OR-10 | Licence: MIT. | EV-12 |
| OR-11 | Commit messages: Conventional Commits with the PB ID, e.g. `feat(router): add round robin [PB-09]`. | EV-13 |
| OR-12 | Ask before: adding a dependency, changing an interface another PB relies on, changing an NFR/AC, any Azure change, or any action not covered by the current PB item. | EV-05, EV-06 |
