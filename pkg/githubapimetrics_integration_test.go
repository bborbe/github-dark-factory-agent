// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	agentlib "github.com/bborbe/agent"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/github-dark-factory-agent/pkg"
)

var _ = Describe("GitHub API recorder integration", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
		GinkgoT().Setenv("GH_TOKEN", "")
	})

	It("records the main API client's round trip (AC 6)", func() {
		reg := prometheus.NewRegistry()
		labels := freshLabels()
		rec := pkg.NewGitHubAPIRecorder(reg, labels)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"draft":true,"head":{"sha":"abc123"}}`))
		}))
		DeferCleanup(srv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", srv.URL, rec)
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())

		Expect(
			callsValue(rec, labels, pkg.GitHubAPIBucketCore, "success"),
		).To(Equal(1.0))
	})

	It("records the /rate_limit preflight's round trip (AC 3)", func() {
		reg := prometheus.NewRegistry()
		labels := freshLabels()
		rec := pkg.NewGitHubAPIRecorder(reg, labels)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.URL.Path).To(Equal("/rate_limit"))
			_, _ = w.Write([]byte(`{"resources":{"core":{"limit":5000,"remaining":5000}}}`))
		}))
		DeferCleanup(srv.Close)

		step := pkg.NewGHTokenCheckStepWithURL("tok", srv.URL+"/rate_limit", rec)
		result, err := step.Run(ctx, nil)
		Expect(err).To(BeNil())
		Expect(result.Status).To(Equal(agentlib.AgentStatusDone))

		Expect(
			callsValue(rec, labels, pkg.GitHubAPIBucketCore, "success"),
		).To(Equal(1.0))
	})

	It("increments one series for both call sites on one registry (AC 6)", func() {
		reg := prometheus.NewRegistry()
		labels := freshLabels()
		rec := pkg.NewGitHubAPIRecorder(reg, labels)

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"draft":true,"head":{"sha":"abc123"}}`))
		}))
		DeferCleanup(apiSrv.Close)

		preflightSrv := httptest.NewServer(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"resources":{"core":{"limit":5000,"remaining":5000}}}`))
			}),
		)
		DeferCleanup(preflightSrv.Close)

		client := pkg.NewGitHubClientWithBaseURL("tok", apiSrv.URL, rec)
		_, err := client.GetPullRequest(ctx, "bborbe", "sandbox", 7)
		Expect(err).To(BeNil())

		step := pkg.NewGHTokenCheckStepWithURL("tok", preflightSrv.URL+"/rate_limit", rec)
		result, err := step.Run(ctx, nil)
		Expect(err).To(BeNil())
		Expect(result.Status).To(Equal(agentlib.AgentStatusDone))

		Expect(
			callsValue(rec, labels, pkg.GitHubAPIBucketCore, "success"),
		).To(Equal(2.0))
	})
})
