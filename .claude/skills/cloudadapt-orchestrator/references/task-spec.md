# Task spec template

Every Tetra worker spec = the fixed header + one role variant. Fill every `<…>`; leave nothing implied.
Specs are self-contained: the worker does not read `docs/agent/` unless the spec names it as an input.

## Fixed header (copy verbatim)
```text
STEP 0: Turn on ponytail before anything else: run `/ponytail full` if your agent has it.
If not, follow these rules for the whole task:
  1. Does it need to exist? If not, skip it and say so.
  2. Reuse what is in the repo, then the Go standard library, before writing new code.
  3. Shortest diff that meets the acceptance check; no abstractions with one implementation.
  4. No scaffolding "for later". Deletion over addition.
  5. Every non-trivial branch, loop or parser leaves one test that fails if it breaks.

PROJECT RULES (CloudAdapt, see AGENTS.md):
- Go standard library + github.com/prometheus/client_golang, or pinned crates in rust/Cargo.toml (no Python, OR-13); any new dependency: stop and ask.
- English only in code, comments, commits. Conventional Commits with the PB ID in the subject, e.g.
  `feat(router): add round robin [PB-09]`, and the AC/NFR IDs in the body.
- Check `git branch --show-current` is your task's branch right before committing.
- Never read or commit secrets, .env, *.tfvars, Terraform state. Never push. Never touch main.
- No Azure changes (terraform apply/destroy, az ... create/delete/update).
- Do not edit docs/agent/, CLAUDE.md or AGENTS.md. Do not run `k6 cloud`.
- Config is JSON + flags, no YAML (Compose files are the only YAML).
- Stay inside the files listed under Ownership. Need another file? Ask with `tetra orch ask --body "<question>" --json`.
- Reporting: `tetra` may not be on your PATH. Use the full path `<TETRA_PATH>` if `tetra` is not found,
  and re-run any `tetra` command that says `Operation not permitted` with escalated permissions.
  Report once with `tetra orch worker-done --task <TASK_ID> --dispatch <DISPATCH_ID> --outcome succeeded|failed --summary "<...>" --json`.
- Before `worker-done`: `make check` passes (`gofmt -l .` prints nothing, `cargo fmt --check`,
  `go vet ./...`, `cargo clippy --all-targets -- -D warnings`, `go test ./...`, `cargo test --release`,
  and `make trace`), then run `trail build`. Report the outputs in your summary.
```

## Contract (fill per sub-task)
```text
TASK: PB-<NN> <role>: <one line>
TARGET: <files / package / environment>
CHANGE: <the concrete result>
CONSTRAINTS: <numbers and rules copied from the AC/NFR, with their IDs, e.g. NFR-09: probe 2 s, timeout 1 s, 2 failures>
OWNERSHIP: may edit <paths>; must not edit <paths>
ACCEPTANCE: <exact commands and expected result, e.g. go test -race ./internal/router/... -run TestActiveWorkRelease passes>
```

## Role variants (append one)
- **execute**: "Implement CHANGE with the tests ACCEPTANCE names. Commit on your branch."
- **assist**: "Write only the files in OWNERSHIP. No Go logic. Commit on your branch and report the commit SHA."
- **QA**: "Do not change production code. Run every ACCEPTANCE command and paste its output.
  Check that each named test exists and passes, including with `-race`. Add missing table tests
  for named ACs only. Report each check as PASS or FAIL."
- **adversarial**: "Write tests that try to break these claims: <must-be-proven list>. Do not
  change production code. A failing test is a valid result: commit it and report it."
- **fallback**: "Previous attempt failed with: <findings/output>. Fix the root cause, not the
  symptom. Do not weaken or delete tests."
