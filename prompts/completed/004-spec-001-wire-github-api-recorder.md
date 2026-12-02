---
status: completed
spec: [001-github-api-counters]
summary: Routed the planning-phase GitHub REST client and the /rate_limit preflight through the shared recorder bound to the pushed registry, populated service/credential/cluster labels from config, updated factory/CLI call sites, and added unit/integration tests plus a changelog entry.
execution_id: be2ba183-72a3-4671-99d8-7095d351576c-exec-004-spec-001-wire-github-api-recorder
dark-factory-version: dev
created: "2026-12-02T15:30:00Z"
queued: "2026-12-02T14:39:11Z"
started: "2026-12-02T14:42:16Z"
completed: "2026-12-02T14:46:19Z"
branch: dark-factory/github-api-counters
---

# Route every GitHub REST call through the shared recorder

<summary>
- Routes every GitHub REST call through the recorder added in the previous prompt.
- Both the main API client and the rate-limit preflight count their calls.
- The recorder is bound to the same registry the process already pushes at exit.
- The service, credential, and cluster labels are populated from configuration.
- A real dispatch now makes the new GitHub API series queryable in Prometheus.
- Local CLI runs keep working without pushing metrics.
- Existing tests are updated for the new constructor signatures.
- Adds a changelog entry for the new metrics.
</summary>

<objective>
Wrap both GitHub REST `*http.Client` instances — the planning-phase client in `pkg/github.go` (`NewGitHubClient`) and the `/rate_limit` preflight in `pkg/steps_gh_token.go` (`newGHTokenCheckStep`) — with the recorder from the previous prompt, bound to the registry the app pushes at exit, so a real dispatch emits `github_api_calls_total` and `github_api_rate_limited_total` attributable to this caller.
</objective>

<context>
Read these first:
- `pkg/githubapimetrics.go` — the recorder, `GitHubAPILabels`, and the bucket/host helpers added in the previous prompt.
- `pkg/github.go` — `NewGitHubClient` / `newGitHubClient` and the `httpGitHubClient` struct.
- `pkg/steps_gh_token.go` — `NewGHTokenCheckStep` / `newGHTokenCheckStep` and the `ghTokenCheckStep` struct.
- `pkg/export_test.go` — the test seams `NewGitHubClientWithBaseURL` and `NewGHTokenCheckStepWithURL`.
- `pkg/factory/factory.go` — `CreateGitHubClient`, `CreateAgent`, `CreateAgentProvider`.
- `main.go` — the Kafka entry point; `Run` builds the registry and pusher and calls the factory.
- `cmd/run-task/main.go` — the local CLI entry point; a second caller of the same factory functions.
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-factory-pattern.md` — factory conventions.
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md` — error style.
- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — the `## Unreleased` entry format.

Both HTTP clients are the ONLY GitHub REST call sites in this binary. There is no separate `cmd/*/main.go` smoke-test binary beyond `cmd/run-task`, which must also be updated.
</context>

<requirements>
1. Add a recording transport to `pkg/githubapimetrics.go` (append it below `IsGitHubRateLimited`). It must pass the inner transport's response and error through UNCHANGED — do not wrap the error; `http.Client` relies on the concrete error type for redirect and timeout handling:

```go
// gitHubAPITransport records one GitHub API round trip per request. It wraps
// the client's existing transport so redirects and the client's own semantics
// are preserved. A nil recorder is a no-op.
type gitHubAPITransport struct {
	inner    http.RoundTripper
	recorder GitHubAPIRecorder
}

func (t *gitHubAPITransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if t.recorder != nil {
		t.recorder.Record(req, resp, err)
	}
	return resp, err
}

// newGitHubAPITransport returns inner wrapped with recorder. When recorder is
// nil it returns inner unchanged, so local-CLI paths that do not push metrics
// pass nil. When inner is nil it falls back to http.DefaultTransport.
func newGitHubAPITransport(inner http.RoundTripper, recorder GitHubAPIRecorder) http.RoundTripper {
	if recorder == nil {
		return inner
	}
	if inner == nil {
		inner = http.DefaultTransport
	}
	return &gitHubAPITransport{inner: inner, recorder: recorder}
}
```

2. `pkg/github.go` — thread the recorder into the main API client:
   - Change `func NewGitHubClient(token string) GitHubClient` to `func NewGitHubClient(token string, recorder GitHubAPIRecorder) GitHubClient`, delegating to `newGitHubClient(token, apiBaseURL, recorder)`.
   - Change `func newGitHubClient(token, baseURL string) *httpGitHubClient` to `func newGitHubClient(token, baseURL string, recorder GitHubAPIRecorder) *httpGitHubClient`. Build the client as `client := &http.Client{Timeout: 15 * time.Second}`, then set `client.Transport = newGitHubAPITransport(client.Transport, recorder)` before storing it in the struct. Keep the existing fields and `Timeout`.

3. `pkg/steps_gh_token.go` — thread the recorder into the `/rate_limit` preflight:
   - Change `func NewGHTokenCheckStep(ghToken string) agentlib.Step` to `func NewGHTokenCheckStep(ghToken string, recorder GitHubAPIRecorder) agentlib.Step`, delegating to `newGHTokenCheckStep(ghToken, rateLimitURL, recorder)`.
   - Change `func newGHTokenCheckStep(ghToken, httpURL string) *ghTokenCheckStep` to `func newGHTokenCheckStep(ghToken, httpURL string, recorder GitHubAPIRecorder) *ghTokenCheckStep`. Build the client as `client := &http.Client{Timeout: 10 * time.Second}`, then set `client.Transport = newGitHubAPITransport(client.Transport, recorder)` before storing it. Keep the existing `token` and `httpURL` fields.

4. `pkg/export_test.go` — update the two test seams to accept the recorder:
   - `func NewGHTokenCheckStepWithURL(token, httpURL string, recorder GitHubAPIRecorder) agentlib.Step` delegating to `newGHTokenCheckStep(token, httpURL, recorder)`.
   - `func NewGitHubClientWithBaseURL(token, baseURL string, recorder GitHubAPIRecorder) GitHubClient` delegating to `newGitHubClient(token, baseURL, recorder)`.

5. Update every existing call site so the tree compiles. Pass `nil` where no recorder is needed:
   - `pkg/steps_misc_test.go`: `pkg.NewGHTokenCheckStep("")` → `pkg.NewGHTokenCheckStep("", nil)`; `pkg.NewGitHubClient("")` → `pkg.NewGitHubClient("", nil)`.
   - `pkg/steps_stub_test.go`: `pkg.NewGHTokenCheckStep("")` → `pkg.NewGHTokenCheckStep("", nil)`.
   - `pkg/github_test.go`: every `pkg.NewGitHubClientWithBaseURL(token, srv.URL)` gains a trailing `nil` argument (5 call sites).
   - `pkg/steps_gh_token_test.go`: every `pkg.NewGHTokenCheckStepWithURL(token, srv.URL)` gains a trailing `nil` argument (6 call sites).
   - `pkg/factory/factory_test.go`: insert a `nil` recorder argument in the `CreateAgentProvider` and `CreateAgent` calls (see step 6 for the new parameter position).

6. `pkg/factory/factory.go` — thread the recorder through the factory. In each of `CreateGitHubClient`, `CreateAgent`, and `CreateAgentProvider`, add a parameter `recorder dfpkg.GitHubAPIRecorder` immediately after the existing `ghToken string` parameter, leaving every other parameter (and its type and position) unchanged:
   - `CreateGitHubClient` returns `dfpkg.NewGitHubClient(ghToken, recorder)`.
   - In `CreateAgent`, replace `dfpkg.NewGHTokenCheckStep(ghToken)` with `dfpkg.NewGHTokenCheckStep(ghToken, recorder)`.
   - `CreateAgentProvider` passes `recorder` through to `CreateAgent` in the same position.

7. `cmd/run-task/main.go` — the local CLI has no registry and pushes no metrics, so pass a nil recorder:
   - `factory.CreateGitHubClient(ghToken)` → `factory.CreateGitHubClient(ghToken, nil)`.
   - In the `factory.CreateAgent(...)` call, insert `nil` immediately after the `ghToken` argument.

8. `main.go` — bind the recorder to the pushed registry and pass it to the factory:
   - Add the import `strconv` (standard library group) and the import alias `dfpkg "github.com/bborbe/github-dark-factory-agent/pkg"` (local group, next to `factory` and `githubauth`).
   - Add a field to the `application` struct next to `PushgatewayURL`/`TaskType`:
     ```go
     Cluster string `required:"false" arg:"cluster" env:"CLUSTER" usage:"Cluster name stamped as the cluster label on github_api_* counters" default:"nuke"`
     ```
   - Extract the App-auth predicate from `resolveAuth` into a method and reuse it. Replace the local `useGitHubApp := a.AppID != 0 && a.InstallationID != 0 && (hasPEMFile || hasPEMContent)` with `if a.useGitHubApp() { ... }`. Remove the now-unused local `hasPEMContent`; keep `hasPEMFile` because it still selects `PEMPath` vs `PEM`. Add:
     ```go
     func (a *application) useGitHubApp() bool {
     	return a.AppID != 0 && a.InstallationID != 0 && (a.PEMKeyFile != "" || a.PEMKey != "")
     }

     func (a *application) credentialLabel() string {
     	if a.useGitHubApp() {
     		return strconv.FormatInt(a.AppID, 10)
     	}
     	return "pat"
     }
     ```
   - Add a helper that keeps `Run` within the funlen budget and centralises the labels:
     ```go
     func (a *application) newGitHubAPIRecorder(registry prometheus.Registerer) dfpkg.GitHubAPIRecorder {
     	return dfpkg.NewGitHubAPIRecorder(registry, dfpkg.GitHubAPILabels{
     		Service:    agentName,
     		Credential: a.credentialLabel(),
     		Cluster:    a.Cluster,
     	})
     }
     ```
   - In `Run`, immediately after `registry := prometheus.NewRegistry()` and `jobMetrics := ...`, add `githubAPIRecorder := a.newGitHubAPIRecorder(registry)`. The pusher already collects `registry`, so the counters are pushed at exit without further change.
   - Pass the recorder: `factory.CreateGitHubClient(resolvedToken, githubAPIRecorder)` and insert `githubAPIRecorder` immediately after the `resolvedToken` argument in the `factory.CreateAgentProvider(...)` call.

9. Add `TestCredentialLabel` to `main_internal_test.go` (package `main`, plain `testing`, same shape as the existing tests there). Table-drive `application.credentialLabel()`:
   - `application{AppID: 4309180, InstallationID: 1, PEMKey: "pem"}` → `"4309180"`.
   - `application{GhToken: "ghp_secret"}` → `"pat"` (the raw token is never the label).
   - `application{}` → `"pat"`.

10. Add integration tests in `pkg/githubapimetrics_integration_test.go` (package `pkg_test`), reusing the `freshLabels()` helper from `pkg/githubapimetrics_test.go`. Each test creates one `prometheus.NewRegistry()`, one recorder on it, and asserts via `testutil.ToFloat64(pkg.GitHubAPICallsTotalForTest(rec).WithLabelValues(...))`:
    - Main client (AC 6): an `httptest.NewServer` returning a PR JSON body; `client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, rec)`; call `GetPullRequest`; assert `bucket="core",outcome="success"` is `1`.
    - Preflight (AC 3): an `httptest.NewServer` returning `{"resources":{"core":{"limit":5000,"remaining":5000}}}` and asserting the request path is `/rate_limit`; `step := pkg.NewGHTokenCheckStepWithURL("tok", srv.URL+"/rate_limit", rec)`; run the step; assert it reaches `agentlib.AgentStatusDone` and `bucket="core",outcome="success"` is `1`.
    - Same recorder and registry across both call sites (AC 6): one registry and recorder; one `httptest` server for the API client and one for the preflight (or a single handler switching on path); drive both; assert `bucket="core",outcome="success"` totals `2`, proving both call sites increment the same series on the same registry.

11. Add a changelog entry: insert an `## Unreleased` section immediately after the frozen preamble and above `## v0.8.7` in `CHANGELOG.md`, with a conventional-prefix bullet, e.g. `- feat: add per-caller github_api_* counters so GitHub API quota burn is attributable to this service`. Follow `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`.

12. Before finishing, run the verification and walk each acceptance criterion against the change.
</requirements>

<constraints>
- Both `http.Client` instances — the main API client (`pkg/github.go` `NewGitHubClient`) and the `/rate_limit` preflight (`pkg/steps_gh_token.go` `newGHTokenCheckStep`) — must be wrapped with the same recorder bound to the same pushed registry.
- No token in any label; `credential` is the App id (`4309180` / `4290340`) or the literal `pat`.
- `CLUSTER` is set by the deploy (`nuke-prod` / `nuke-dev`); the code default `nuke` is only a fallback.
- No new `/metrics` HTTP server; the recorder only feeds the existing push at exit.
- No changes to other services' counters.
- The transport wrapper returns the inner response and error unchanged — do not wrap the transport error.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- Errors are wrapped via `github.com/bborbe/errors` where errors are returned.
</constraints>

<verification>
Run `make precommit` — must pass (it runs `ensure`, `format`, `generate`, `shellcheck`, `test`, `check`, `addlicense`).
</verification>
