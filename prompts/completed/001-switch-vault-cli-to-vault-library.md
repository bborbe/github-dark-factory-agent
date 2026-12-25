---
status: completed
summary: Switched vault domain imports from github.com/bborbe/vault-cli/pkg/domain to github.com/bborbe/vault/pkg/domain, bumped github.com/bborbe/agent to v0.159.1 and github.com/bborbe/vault to v0.7.0, and added the Unreleased changelog entry; existing test suite passes without new tests since this is an import-path and dependency swap with no behavior change.
execution_id: github-dark-factory-agent-vault-library-exec-001-switch-vault-cli-to-vault-library
dark-factory-version: v0.201.8
created: "2026-12-25T23:37:10Z"
queued: "2026-12-25T23:37:10Z"
started: "2026-12-25T23:38:01Z"
completed: "2026-12-25T23:40:41Z"
---

# Switch vault-cli imports to github.com/bborbe/vault

<summary>
- The github-dark-factory-agent code takes its shared vault types from the standalone vault library instead of the vault command-line tool
- The dependency on the agent library is bumped to the release that uses the shared vault library
- No source file imports the vault command-line tool's packages any more
- The dependency list names the new library and drops the old one
- Runtime behavior is unchanged and the existing test suite still passes
- A changelog entry records the switch
</summary>

<objective>
Move github-dark-factory-agent's dependency on the vault domain types from the CLI module `github.com/bborbe/vault-cli` to the shared library `github.com/bborbe/vault`, and bump `github.com/bborbe/agent` to the release that uses the library, so it no longer depends on the CLI as a library.
</objective>

<context>
This repository has no root `CLAUDE.md`; it has `docs/dod.md` (the `validationPrompt`). Read the container execution rules at `/home/node/.claude/CLAUDE.md` and the coding plugin docs at `/home/node/.claude/plugins/marketplaces/coding/docs/`: `changelog-guide.md` (the required conventional prefix and `## Unreleased` placement rules) and `go-precommit.md`.
`github.com/bborbe/vault-cli/pkg/domain` (v0.218.0) and `github.com/bborbe/vault/pkg/domain` (v0.7.0) are NOT type aliases: each defines its own named types, and `TaskPhase` and `TaskStatus` are distinct types in the two modules. The repo uses only `domain.TaskPhase` and its constants (`TaskPhasePlanning`, `TaskPhaseExecution`, `TaskPhaseAIReview`, `TaskPhaseHumanReview`), which are identical in both modules; other files in the package have diverged, which is irrelevant here. The exported API now carries `vault/pkg/domain` types.
`github.com/bborbe/agent` is at v0.152.1, which still requires `vault-cli`; the target `v0.159.1` is the release that uses `github.com/bborbe/vault`. Bumping agent to v0.159.1 and switching this repo's import together keeps the domain types identical and lets `go mod tidy` drop `vault-cli` completely.
`go.mod` currently requires `github.com/bborbe/vault-cli v0.218.0` and `github.com/bborbe/agent v0.152.1`; the target releases are `github.com/bborbe/vault v0.7.0` and `github.com/bborbe/agent v0.159.1`.
</context>

<requirements>
1. In every Go file that imports `github.com/bborbe/vault-cli/pkg/domain`, replace the import path with `github.com/bborbe/vault/pkg/domain` (keep any existing import alias). The files are:
   - cmd/run-task/main.go
   - main.go
   - main_internal_test.go
   - pkg/factory/factory.go
   - pkg/steps_ai_review.go
   - pkg/steps_execution.go
   - pkg/steps_planning.go
2. Run `go get github.com/bborbe/vault@v0.7.0 github.com/bborbe/agent@v0.159.1` and then `go mod tidy`, so `go.mod` requires `github.com/bborbe/vault v0.7.0` and `github.com/bborbe/agent v0.159.1` and no longer names `github.com/bborbe/vault-cli`. The bump also raises shared dependencies (in practice `ginkgo`/`gomega` and drops the indirect `counterfeiter` in `go.mod`, with matching `go.sum` churn); that is expected — do not pin them back. If `go build` fails on an `agent` API, stop and report the exact compile error; do not edit call sites (v0.159.1 requires no call-site change).
3. Add a `## Unreleased` section directly below the `# Changelog` preamble (after the Keep a Changelog paragraph) and above the newest `## vX.Y.Z` header (currently `## v0.14.3`) in `CHANGELOG.md`, with one bullet:
   `- refactor: switch vault domain types from github.com/bborbe/vault-cli/pkg/domain to github.com/bborbe/vault/pkg/domain and bump github.com/bborbe/agent to v0.159.1`
4. Before finishing, re-run the verification commands and confirm they pass; walk each summary bullet against the change. No new test is required: this is an import-path and dependency swap with no new behavior, and the existing suite (run by `make precommit`'s `test` target) compiles and exercises the new `vault/pkg/domain` types; say so in your final message.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git
- Do NOT change runtime behavior and do NOT add, remove or rename any types or methods — the only code change is the `pkg/domain` import path (the exported API keeps its names and now carries `vault/pkg/domain` types; that is expected)
- Do NOT bump the version or create a tag
- Keep the pre-existing `exclude cloud.google.com/go v0.26.0` line in `go.mod` — it predates this change; do not remove it
- Do NOT run `go mod vendor`
- Do NOT hand-edit `go.mod` or `go.sum`; let `go get` and `go mod tidy` write them
- Do NOT touch any file other than the Go imports, `go.mod`, `go.sum`, and `CHANGELOG.md`
- Existing tests must still pass
</constraints>

<verification>
- `make precommit` — must pass.
- `! grep -rq 'github.com/bborbe/vault-cli' --include='*.go' .` — must succeed (no Go import left).
- `! grep -q 'github.com/bborbe/vault-cli' go.mod` — must succeed (module no longer required).
- `! grep -q 'github.com/bborbe/vault-cli' go.sum` — must succeed (go.sum cleaned).
- `grep -q 'github.com/bborbe/vault v0.7.0' go.mod` — must succeed.
- `grep -q 'github.com/bborbe/agent v0.159.1' go.mod` — must succeed.
- `grep -q '^## Unreleased' CHANGELOG.md` — must succeed.
- `awk '/^## /{sec=$0} /vault\/pkg\/domain/{print "sits under: " sec}' CHANGELOG.md` — must print `sits under: ## Unreleased`.
</verification>
