---
status: completed
approved: "2026-12-02T14:06:46Z"
generating: "2026-12-02T14:09:56Z"
prompted: "2026-12-02T14:26:02Z"
verifying: "2026-12-02T14:46:19Z"
completed: "2026-12-02T14:46:25Z"
branch: dark-factory/github-api-counters
---

## Summary

- Add per-caller GitHub API counters (`github_api_calls_total`, `github_api_rate_limited_total`) to `github-dark-factory-agent`, matching `github-build-watcher` v0.6.0 (`pkg/githubapimetrics.go`) and `github-pr-watcher` v0.20.0.
- Count every REST call by `service`, `credential`, `bucket`, `outcome`, and `cluster`, deriving `bucket` from the request path.
- Count the `/rate_limit` preflight too — it uses its own `http.Client`.
- Push via the existing pushgateway at process exit; no new metrics server.

## Problem

`github-dark-factory-agent` authenticates as GitHub App `4309180` (prod) / `4290340` (dev) and makes hand-rolled REST calls, but reports nothing about how much of the GitHub quota it spends. When the shared `4309180` installation rate-limits, there is no way to attribute the burn to this caller without reading its code and logs.

## Goal

A Prometheus series `github_api_calls_total{service="github-dark-factory-agent",credential="4309180",bucket="core",outcome="success",cluster="nuke-prod"}` exists and is non-zero after a real dispatch, answering "who consumed the quota" in one query.

## Non-goals

- No new `/metrics` HTTP server (the workload is a Job that pushes at exit).
- No changes to other services' counters.
- No new rate-limit `class` values — `class="unclassified"` is deliberate future-proofing, matching the sibling contract.

## Assumptions

- The counters register on the app's own `prometheus.NewRegistry()` (`main.go`), not the package-default registry the sibling uses (`prometheus.MustRegister`). The app pushes that registry at exit, so a counter registered anywhere else is silently dropped.
- `CLUSTER` is set by the deploy (`nuke-prod` / `nuke-dev`); the code default (`nuke`) is only a fallback for a host that sets nothing.
- `PUSHGATEWAY_URL` is reachable at process exit.
- The two `http.Client` instances named in Constraints are the only GitHub REST call sites.

## Do-Nothing Option

Leave the agent reporting nothing. The shared `4309180` installation's hourly burn stays unattributable: when the quota exhausts, an operator must read this service's code and logs to guess whether it was the consumer. This change makes that a one-query answer.

## Acceptance Criteria

- [ ] `NewGitHubAPIRecorder(reg, labels)` registers both counters on `reg` and pre-initialises every bounded combination to 0: gathering `reg` yields exactly **6** `github_api_calls_total` series (3 buckets × 2 outcomes) and exactly **3** `github_api_rate_limited_total` series (3 buckets × 1 class), each with value 0.
- [ ] `bucket` derives from the request path, and a response's `X-RateLimit-Resource` cannot move a call. A table test records `GET https://api.github.com/search/issues` with a response carrying `X-RateLimit-Resource: core` and asserts `bucket="search"`; `/graphql` → `graphql`; `/repos/x` → `core`; `/rate_limit` → `core`.
- [ ] The `/rate_limit` preflight is counted as `bucket="core"` **through its own client** (`newGHTokenCheckStep`), proven by driving the preflight against an `httptest` server and asserting `github_api_calls_total{bucket="core"}` incremented once — not merely by the recorder unit test.
- [ ] `cluster` reads from the `CLUSTER` env with code default `nuke`; a test setting `CLUSTER=nuke-dev`, constructing the recorder with an empty `Cluster`, and recording one call asserts the gathered text contains `cluster="nuke-dev"`.
- [ ] No token appears in any label. Gathering the registry, `credential` ∈ {`4309180`,`4290340`,`pat`}, and no label value matches `ghs_|ghp_|github_pat_`.
- [ ] Both REST call sites are wrapped: an `httptest`-driven test through `NewGitHubClient` and one through `newGHTokenCheckStep` each increment `github_api_calls_total` on the same registry.
- [ ] The registry the app pushes contains the series: a test builds the app's registry, records one call, and asserts `testutil.CollectAndCount(reg, "github_api_calls_total")` is non-zero — proving the counter is wired to the pushed registry, not the default.
- [ ] `make precommit` exits 0.

## Verification

- **Rung 2 (container-executable):** `make precommit` exits 0.
- **Rung 3 (operator-executable):** after a real dispatch, query the nuke prod Prometheus pod proxy for `github_api_calls_total{service="github-dark-factory-agent",credential="4309180"}` and confirm ≥ 1 series with `cluster="nuke-prod"` (the pushgateway renames the pushed `job` label to `exported_job`; query by `service`/`credential`).
  - `deploy_check: kubectlnukeprod -n monitoring get --raw '/api/v1/namespaces/monitoring/services/http:prometheus:9090/proxy/api/v1/query?query=count(github_api_calls_total%7Bservice%3D%22github-dark-factory-agent%22%7D)'`
  - `deploy_target: nuke-prod`

## Desired Behavior

1. Every REST call through either client increments `github_api_calls_total` for its request-path bucket.
2. The `/rate_limit` preflight increments it too.
3. `github_api_rate_limited_total` pre-initialises to zero with `class="unclassified"`.
4. Counters are collected by the registry pushed at exit.

## Failure Modes

| Failure | Behavior | Recovery |
|---|---|---|
| Transport error mid-call (`err != nil`) | `github_api_calls_total` increments with `outcome="error"` | None needed — the counter reflects the failed attempt |
| Pushgateway unavailable at exit | Counters are lost for that run; `main.go` logs a warning | Operator re-runs the Job; the series appears after the next successful exit |
| Redirect hop to a non-GitHub host (e.g. blob storage) | Not counted (`IsGitHubAPIRequest` filters by host) | None needed — it spends no GitHub quota |
| Retry of the same request | Counted per attempt (each round trip is a call) | Intended — quota is spent per attempt |

## Security / Abuse Cases

- **Risk:** a token leaking into a label value is pushed to a shared pushgateway and becomes permanently scrapeable.
- **Mitigation:** `credential` is the App id (`4309180` / `4290340`) or the literal `pat`; no token is ever passed to a label.
- **Probe:** gather the registry and assert no label value matches `ghs_|ghp_|github_pat_`.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Metrics package: counter vecs, label set, path→bucket, pre-init, registry binding | 1, 3 | 1, 2, 5 | — |
| 2 | Wrap both `http.Client`s with one recorder | 1, 2 | 3, 6 | 1 |
| 3 | `main.go` wiring: registry binding + `CLUSTER`/credential labels | 3, 4 | 4, 7 | 1 |
| 4 | Tests + pushgateway smoke | — | 2, 5, 8, Rung 3 | 2, 3 |

## Constraints

- Both `http.Client` instances — the main API client (`pkg/github.go` `NewGitHubClient`) and the `/rate_limit` preflight (`pkg/steps_gh_token.go` `newGHTokenCheckStep`) — must be wrapped with the same recorder bound to the same pushed registry.
- No token in any label; `credential` is the App id.
- Port the recorder from `github-build-watcher` v0.6.0 `pkg/githubapimetrics.go`, adapting it to bind to a passed `prometheus.Registerer` instead of `init()` + the default registry.
