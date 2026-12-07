// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/github-dark-factory-agent/pkg"
)

var _ = Describe("GitHubClient", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
		// currentToken prefers the live process value, so an ambient GH_TOKEN
		// (a dev shell, or the dark-factory execution phase that exports it)
		// would override the captured token these specs assert on. Each spec
		// opts in to the value it wants to observe.
		GinkgoT().Setenv("GH_TOKEN", "")
	})

	It("prefers the live GH_TOKEN over the token captured at construction", func() {
		// Installation tokens expire after 60 minutes and the execution phase
		// re-mints before its push; ai_review runs later in the same process, so
		// its REST calls must use the refreshed value, not the startup one.
		GinkgoT().Setenv("GH_TOKEN", "live")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(Equal("token live"))
			_, _ = w.Write([]byte(`{"draft":true,"head":{"sha":"abc123"}}`))
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("captured", srv.URL, nil)
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())
	})

	It("sends no Authorization header when neither a live nor a captured token exists", func() {
		// Public repos need no credential; an empty header must not become a
		// bare "token " prefix that GitHub rejects.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(BeEmpty())
			_, _ = w.Write([]byte(`{"draft":true,"head":{"sha":"abc123"}}`))
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("", srv.URL, nil)
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())
	})

	It("GetPullRequest parses draft flag and head sha", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.URL.Path).To(Equal("/repos/bborbe/sandbox/pulls/7"))
			Expect(r.Header.Get("Authorization")).To(Equal("token tok"))
			_, _ = w.Write([]byte(`{"draft":true,"head":{"sha":"abc123"}}`))
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, nil)
		info, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())
		Expect(info.Draft).To(BeTrue())
		Expect(info.HeadSHA).To(Equal("abc123"))
	})

	It("ListPullRequestFiles parses filenames", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(
				[]byte(`[{"filename":"specs/in-progress/foo.md"},{"filename":"README.md"}]`),
			)
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, nil)
		files, err := client.ListPullRequestFiles(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())
		Expect(files).To(ConsistOf("specs/in-progress/foo.md", "README.md"))
	})

	It("returns an error on a non-200 response", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, nil)
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).NotTo(BeNil())
	})

	It("retries a short 429 and succeeds", func() {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if atomic.AddInt32(&requests, 1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte(`{"draft":true,"head":{"sha":"abc123"}}`))
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, nil)
		info, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())
		Expect(info.HeadSHA).To(Equal("abc123"))
		Expect(atomic.LoadInt32(&requests)).To(Equal(int32(2)))
	})

	It("defers a 429 whose requested wait exceeds MaxWait", func() {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&requests, 1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, nil)
		start := time.Now()
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		elapsed := time.Since(start)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("HTTP 429"))
		Expect(atomic.LoadInt32(&requests)).To(Equal(int32(1)))
		Expect(elapsed).To(BeNumerically("<", 5*time.Second))
	})

	It("bounds the accumulated retry sleep inside the client timeout", func() {
		// A four-second Retry-After is at or below a five-second MaxWait, so
		// under that old bound it would be slept once per attempt — 5 × 4s =
		// 20s total, past the 15-second client timeout. At the one-second
		// bound it exceeds MaxWait and is deferred immediately, so the call
		// returns the real 429 after a single request instead of retrying.
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&requests, 1)
			w.Header().Set("Retry-After", "4")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, nil)
		start := time.Now()
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		elapsed := time.Since(start)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("HTTP 429"))
		Expect(err.Error()).NotTo(ContainSubstring("context deadline exceeded"))
		Expect(atomic.LoadInt32(&requests)).To(Equal(int32(1)))
		Expect(elapsed).To(BeNumerically("<", 5*time.Second))
	})

	It("does not retry a plain 403", func() {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&requests, 1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Forbidden"}`))
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, nil)
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("HTTP 403"))
		Expect(atomic.LoadInt32(&requests)).To(Equal(int32(1)))
	})
})

var _ = Describe("GITHUB_API_BASE_URL seam", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
		GinkgoT().Setenv("GH_TOKEN", "")
	})

	It("keeps api.github.com when GITHUB_API_BASE_URL is unset", func() {
		GinkgoT().Setenv("GITHUB_API_BASE_URL", "")
		Expect(pkg.APIBaseFromEnv()).To(Equal("https://api.github.com"))
		Expect(pkg.RateLimitURLFromEnv()).To(Equal("https://api.github.com/rate_limit"))
	})

	It("redirects the production client's REST calls at the override", func() {
		// The seam exists so a controlled rate-limit probe can reach a stub
		// through the *production* constructor — a test-only constructor proves
		// nothing about what the deployed binary reads.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.URL.Path).To(Equal("/repos/bborbe/sandbox/pulls/7"))
			_, _ = w.Write([]byte(`{"draft":true,"head":{"sha":"abc123"}}`))
		}))
		DeferCleanup(srv.Close)
		GinkgoT().Setenv("GITHUB_API_BASE_URL", srv.URL)

		info, err := pkg.NewGitHubClient("", nil).GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())
		Expect(info.HeadSHA).To(Equal("abc123"))
	})

	It("redirects the production token-check step at the override", func() {
		// The preflight runs before every phase, so a preflight left on real
		// GitHub fails the agent before the REST call ever reaches the stub.
		var hit int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.URL.Path).To(Equal("/rate_limit"))
			atomic.AddInt32(&hit, 1)
			_, _ = w.Write([]byte(`{"resources":{"core":{"limit":5000,"remaining":5000}}}`))
		}))
		DeferCleanup(srv.Close)
		GinkgoT().Setenv("GITHUB_API_BASE_URL", srv.URL)

		_, err := pkg.NewGHTokenCheckStep("tok", nil).Run(ctx, nil)
		Expect(err).To(BeNil())
		Expect(atomic.LoadInt32(&hit)).To(Equal(int32(1)))
	})

	It("derives the token-check URL from the same override", func() {
		// One env var must move both clients; a preflight left on real GitHub
		// would fail before the REST call ever reached the stub.
		GinkgoT().Setenv("GITHUB_API_BASE_URL", "http://api.github.com:8080/")
		Expect(pkg.RateLimitURLFromEnv()).To(Equal("http://api.github.com:8080/rate_limit"))
	})
})
