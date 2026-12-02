---
status: completed
spec: [001-github-api-counters]
summary: Added pkg/githubapimetrics.go with a caller-registry-bound GitHubAPIRecorder, its test accessors, comprehensive Ginkgo tests, and a CHANGELOG Unreleased entry; make precommit passes.
execution_id: be2ba183-72a3-4671-99d8-7095d351576c-exec-001-spec-001-github-api-metrics
dark-factory-version: dev
created: "2026-12-02T15:30:00Z"
queued: "2026-12-02T14:31:58Z"
started: "2026-12-02T14:31:59Z"
completed: "2026-12-02T14:42:16Z"
branch: dark-factory/github-api-counters
---

# Add the GitHub API counters package

<summary>
- Adds a reusable recorder that counts GitHub API calls and rate-limit responses.
- Both counters are registered on a metrics registry supplied by the caller, so they travel with the registry the process already pushes.
- Every bucket/outcome combination is pre-set to zero, so dashboards see a flat line from startup instead of missing data.
- The rate-limit bucket is derived from the request path, never from a response header.
- Requests that spend no GitHub quota (redirects to storage hosts) are not counted.
- The cluster label falls back to the CLUSTER environment variable, defaulting to "nuke".
- No token can ever appear in a label value; the credential is the App id or the literal "pat".
- Nothing is wired into the HTTP clients yet; existing behavior is unchanged.
</summary>

<objective>
Add `pkg/githubapimetrics.go` — a port of `github-build-watcher` v0.6.0's `pkg/githubapimetrics.go`, adapted to bind both counters to a caller-supplied `prometheus.Registerer` instead of `init()` plus the default registry — so the counters can be collected by the registry the app pushes at exit. This prompt ships the metrics package and its unit tests only; wiring the two HTTP clients happens in the next prompt.
</objective>

<context>
Read these first:
- `pkg/github.go` and `pkg/steps_gh_token.go` — the two `*http.Client` instances the next prompt will wrap. Confirm they are the only GitHub REST call sites.
- `pkg/github_test.go`, `pkg/steps_gh_token_test.go`, `pkg/pkg_suite_test.go` — the Ginkgo/Gomega test style and the `pkg_test` external test package.
- `pkg/export_test.go` — the existing test seams; you will add two accessors here.
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-prometheus-metrics-guide.md` — counter pre-initialization and naming rules.
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md` — Ginkgo test conventions.

The sibling implementation this is ported from lives outside this repo and is NOT reachable from the container. The full adapted source is inlined below so the port is exact; do not attempt to fetch the sibling module.
</context>

<requirements>
1. Create `pkg/githubapimetrics.go` with the license header used by every Go file in this repo (copy the first three lines from `pkg/github.go`). Use exactly this content (it is the sibling implementation adapted to a passed `prometheus.Registerer`, with the loopback host acceptance documented for the httptest-driven integration tests that arrive in the next prompt):

```go
package pkg

import (
	"net/http"
	"os"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// GitHub rate-limit buckets. Each is an independent quota: core is the
// installation token's hourly budget, search is 30/min, graphql is metered in
// points.
const (
	GitHubAPIBucketCore    = "core"
	GitHubAPIBucketSearch  = "search"
	GitHubAPIBucketGraphQL = "graphql"
)

// GitHubAPIClassUnclassified is the only rate-limit class emitted until a
// classification rule separating primary exhaustion from secondary rate
// limiting exists. The label is always present; no other value is guessed.
const GitHubAPIClassUnclassified = "unclassified"

const (
	githubAPIOutcomeSuccess = "success"
	githubAPIOutcomeError   = "error"
)

var (
	githubAPIBuckets  = []string{GitHubAPIBucketCore, GitHubAPIBucketSearch, GitHubAPIBucketGraphQL}
	githubAPIOutcomes = []string{githubAPIOutcomeSuccess, githubAPIOutcomeError}
	githubAPIClasses  = []string{GitHubAPIClassUnclassified}
)

// GitHubAPILabels are the per-process label values stamped on every GitHub API
// counter. Credential carries the App id (or the literal "pat"), never a token.
type GitHubAPILabels struct {
	Service    string
	Credential string
	Cluster    string
}

// GitHubAPIRecorder counts one GitHub API round trip.
type GitHubAPIRecorder interface {
	// Record counts the round trip of req. resp is nil and err non-nil on a
	// transport error.
	Record(req *http.Request, resp *http.Response, err error)
}

// NewGitHubAPIRecorder returns a recorder that registers both counters on reg
// and stamps labels on every count. Every bounded label combination is
// pre-initialised to zero so rate() and absent() queries see the series before
// the first call of that kind. When labels.Cluster is empty it is resolved from
// the CLUSTER env (default "nuke").
func NewGitHubAPIRecorder(reg prometheus.Registerer, labels GitHubAPILabels) GitHubAPIRecorder {
	callsTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "github_api_calls_total",
		Help: "GitHub API calls by calling service, credential (App id), rate-limit bucket derived from the request path, outcome and cluster.",
	}, []string{"service", "credential", "bucket", "outcome", "cluster"})
	rateLimitedTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "github_api_rate_limited_total",
		Help: "GitHub API responses that were rate limited (429, or 403 with exhausted quota or Retry-After), by calling service, credential, bucket, class and cluster.",
	}, []string{"service", "credential", "bucket", "class", "cluster"})
	reg.MustRegister(callsTotal, rateLimitedTotal)

	if labels.Cluster == "" {
		labels.Cluster = resolveCluster()
	}

	for _, bucket := range githubAPIBuckets {
		for _, outcome := range githubAPIOutcomes {
			callsTotal.WithLabelValues(
				labels.Service, labels.Credential, bucket, outcome, labels.Cluster,
			).Add(0)
		}
		for _, class := range githubAPIClasses {
			rateLimitedTotal.WithLabelValues(
				labels.Service, labels.Credential, bucket, class, labels.Cluster,
			).Add(0)
		}
	}
	return &githubAPIRecorder{labels: labels, callsTotal: callsTotal, rateLimitedTotal: rateLimitedTotal}
}

// resolveCluster returns the CLUSTER env value, or "nuke" when unset.
func resolveCluster() string {
	if cluster := os.Getenv("CLUSTER"); cluster != "" {
		return cluster
	}
	return "nuke"
}

type githubAPIRecorder struct {
	labels           GitHubAPILabels
	callsTotal       *prometheus.CounterVec
	rateLimitedTotal *prometheus.CounterVec
}

func (r *githubAPIRecorder) Record(req *http.Request, resp *http.Response, err error) {
	if !IsGitHubAPIRequest(req) {
		return
	}
	bucket := GitHubAPIBucket(req)
	outcome := githubAPIOutcomeSuccess
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		outcome = githubAPIOutcomeError
	}
	r.callsTotal.WithLabelValues(
		r.labels.Service, r.labels.Credential, bucket, outcome, r.labels.Cluster,
	).Inc()
	if err == nil && IsGitHubRateLimited(resp) {
		r.rateLimitedTotal.WithLabelValues(
			r.labels.Service,
			r.labels.Credential,
			bucket,
			GitHubAPIClassUnclassified,
			r.labels.Cluster,
		).Inc()
	}
}

// IsGitHubAPIRequest reports whether req targets the GitHub API and so spends
// quota. Redirect hops to other hosts (e.g. blob storage) share the transport
// but spend no GitHub quota and are not counted. Loopback hosts are accepted so
// the httptest-driven integration tests exercise the same counting path; a
// production redirect never targets loopback.
func IsGitHubAPIRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	switch req.URL.Hostname() {
	case "api.github.com", "localhost", "127.0.0.1", "::1":
		return true
	}
	// GitHub Enterprise Server serves the API under /api/v3 and /api/graphql.
	return strings.HasPrefix(req.URL.Path, "/api/v3/") || req.URL.Path == "/api/graphql"
}

// GitHubAPIBucket derives the rate-limit bucket from the request path. It never
// reads a response: the response's X-RateLimit headers describe whichever
// bucket answered, which is how a search response once masqueraded as core.
func GitHubAPIBucket(req *http.Request) string {
	if req == nil || req.URL == nil {
		return GitHubAPIBucketCore
	}
	path := strings.TrimPrefix(req.URL.Path, "/api/v3")
	switch {
	case strings.HasPrefix(path, "/search/"):
		return GitHubAPIBucketSearch
	case path == "/graphql" || req.URL.Path == "/api/graphql":
		return GitHubAPIBucketGraphQL
	default:
		return GitHubAPIBucketCore
	}
}

// IsGitHubRateLimited reports whether resp is a rate-limit rejection: a 429,
// or a 403 carrying an exhausted X-RateLimit-Remaining or a Retry-After.
func IsGitHubRateLimited(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		return resp.Header.Get("X-RateLimit-Remaining") == "0" ||
			resp.Header.Get("Retry-After") != ""
	default:
		return false
	}
}
```

2. Add two test accessors to `pkg/export_test.go` so external tests can read a specific series with `testutil.ToFloat64`. Add the `prometheus` import (`github.com/prometheus/client_golang/prometheus`) to that file:

```go
// GitHubAPICallsTotalForTest exposes the calls counter vec so tests can read a
// specific series value with testutil.ToFloat64.
func GitHubAPICallsTotalForTest(rec GitHubAPIRecorder) *prometheus.CounterVec {
	r, ok := rec.(*githubAPIRecorder)
	if !ok {
		panic("GitHubAPICallsTotalForTest: recorder is not a *githubAPIRecorder")
	}
	return r.callsTotal
}

// GitHubAPIRateLimitedTotalForTest exposes the rate-limited counter vec so
// tests can read a specific series value with testutil.ToFloat64.
func GitHubAPIRateLimitedTotalForTest(rec GitHubAPIRecorder) *prometheus.CounterVec {
	r, ok := rec.(*githubAPIRecorder)
	if !ok {
		panic("GitHubAPIRateLimitedTotalForTest: recorder is not a *githubAPIRecorder")
	}
	return r.rateLimitedTotal
}
```

3. Create `pkg/githubapimetrics_test.go` in package `pkg_test` (external), using Ginkgo/Gomega and `testutil` from `github.com/prometheus/client_golang/prometheus/testutil`. Add a `freshLabels()` helper that returns a `pkg.GitHubAPILabels` with a unique `Service` (use an `atomic.Int64` suffix so tests never share a series), `Credential: "4309180"`, `Cluster: "nuke"`. Add helpers that read a series value via `testutil.ToFloat64(pkg.GitHubAPICallsTotalForTest(rec).WithLabelValues(...))` and the rate-limited equivalent. Cover every case below; each test uses a fresh `prometheus.NewRegistry()` and its own recorder.

4. Pre-initialization (AC 1): after `NewGitHubAPIRecorder(reg, labels)`, `testutil.GatherAndCount(reg, "github_api_calls_total")` must return exactly `6`, and `testutil.GatherAndCount(reg, "github_api_rate_limited_total")` exactly `3`. Assert every bucket × outcome calls series and every bucket × `unclassified` rate-limited series reads `0`.

5. Bucket derivation (AC 2): a `DescribeTable` over `pkg.GitHubAPIBucket`:
   - `https://api.github.com/search/issues` → `search`
   - `https://api.github.com/search/code` → `search`
   - `https://api.github.com/graphql` → `graphql`
   - `https://api.github.com/repos/o/r` → `core`
   - `https://api.github.com/rate_limit` → `core`
   - `https://api.github.com/repos/o/search/contents` → `core` (a path that merely contains "search" is not the search bucket)
   - `https://ghe.example.com/api/v3/search/issues` → `search`
   - `https://ghe.example.com/api/graphql` → `graphql`

6. Response header cannot move a call (AC 2): record a request for `https://api.github.com/search/issues` with a `200` response carrying header `X-RateLimit-Resource: core`. Assert `bucket="search",outcome="success"` is `1` and `bucket="core",outcome="success"` is `0`.

7. Cluster env fallback (AC 4): `GinkgoT().Setenv("CLUSTER", "nuke-dev")`, construct a recorder with an empty `Cluster`, record one call for an `https://api.github.com/...` request, then gather `reg` and assert at least one series carries label `cluster="nuke-dev"`.

8. No token in labels (AC 5): gather `reg` and walk every label pair. Assert every `credential` label value is one of `{"4309180", "4290340", "pat"}`, and assert no label value matches the regex `ghs_|ghp_|github_pat_`.

9. Registry binding (AC 7): build a fresh registry, create a recorder on it, record one call, and assert `testutil.CollectAndCount(reg, "github_api_calls_total")` is greater than `0` (the counter is on the supplied registry, not the package-default one).

10. Outcome and rate-limit failure modes:
    - `200` response → `outcome="success"`, no rate-limited increment.
    - transport error (`err != nil`, `resp == nil`) → `outcome="error"`, no rate-limited increment.
    - `429` → `outcome="error"` and one `github_api_rate_limited_total{bucket="core",class="unclassified"}` increment.
    - `403` with `X-RateLimit-Remaining: 0` → rate-limited increment.
    - `403` with `Retry-After: 60` → rate-limited increment.
    - `403` with `X-RateLimit-Remaining: 4999` → no rate-limited increment.
    - redirect hop to `https://pipelines.blob.core.windows.net/logs/1.txt` → no call increment (spends no GitHub quota).

11. Add `DescribeTable` coverage for `pkg.IsGitHubAPIRequest` (`api.github.com` true, `https://ghe.example.com/api/v3/repos/o/r` true, `http://127.0.0.1:1234/rate_limit` true, `https://pipelines.blob.core.windows.net/logs/1.txt` false) and for `pkg.IsGitHubRateLimited` (429 true, 403 with remaining 0 true, 403 with Retry-After true, 403 with remaining 4999 false, 200 false).

12. Do NOT add a `//counterfeiter:generate` annotation for `GitHubAPIRecorder` and do NOT generate a mock. Tests use the real recorder bound to a fresh registry.

13. Before finishing, run the verification and walk each acceptance criterion against the change.
</requirements>

<constraints>
- No new `/metrics` HTTP server — the workload is a Job that pushes at exit.
- No changes to other services' counters.
- No new rate-limit `class` values — `class="unclassified"` is deliberate future-proofing.
- Counters register on the registry passed to `NewGitHubAPIRecorder`, never on the package-default registry.
- Port the recorder from `github-build-watcher` v0.6.0, adapting it to a passed `prometheus.Registerer` instead of `init()` + the default registry.
- No token in any label; `credential` is the App id or the literal `pat`.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- Errors are wrapped via `github.com/bborbe/errors` where errors are returned; this package returns no errors.
</constraints>

<verification>
Run `make precommit` — must pass (it runs `ensure`, `format`, `generate`, `shellcheck`, `test`, `check`, `addlicense`).
</verification>
