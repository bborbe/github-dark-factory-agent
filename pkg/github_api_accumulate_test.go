// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/github-dark-factory-agent/pkg"
)

const pushgatewayMetrics = `# HELP github_api_calls_total GitHub API calls by calling service
# TYPE github_api_calls_total counter
github_api_calls_total{agent="github-dark-factory-agent",bucket="core",cluster="nuke-prod",credential="4309180",instance="",job="agent_job_github_dark_factory_agent",outcome="success",service="github-dark-factory-agent",task_type="dark-factory-implement"} 10
github_api_calls_total{agent="github-dark-factory-agent",bucket="core",cluster="nuke-prod",credential="4309180",instance="",job="agent_job_github_dark_factory_agent",outcome="error",service="github-dark-factory-agent",task_type="dark-factory-implement"} 2
github_api_calls_total{agent="github-dark-factory-agent",bucket="core",cluster="nuke-prod",credential="4309180",instance="",job="agent_job_github_dark_factory_agent",outcome="success",service="github-dark-factory-agent",task_type="other-task"} 7
github_api_calls_total{agent="other-agent",bucket="core",cluster="nuke-prod",credential="999",instance="",job="agent_job_github_dark_factory_agent",outcome="success",service="github-dark-factory-agent",task_type="dark-factory-implement"} 50
# HELP github_api_rate_limited_total GitHub API responses that were rate limited
# TYPE github_api_rate_limited_total counter
github_api_rate_limited_total{agent="github-dark-factory-agent",bucket="core",class="unclassified",cluster="nuke-prod",credential="4309180",instance="",job="agent_job_github_dark_factory_agent",service="github-dark-factory-agent",task_type="dark-factory-implement"} 3
`

func accumulateGroupMatch() map[string]string {
	return map[string]string{
		"job":       "agent_job_github_dark_factory_agent",
		"agent":     "github-dark-factory-agent",
		"task_type": "dark-factory-implement",
	}
}

var _ = Describe("Previous counter accumulation", func() {
	It("reads only the previous values pushed under the matching group", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.URL.Path).To(Equal("/metrics"))
			_, _ = w.Write([]byte(pushgatewayMetrics))
		}))
		DeferCleanup(srv.Close)

		previous, err := pkg.ReadPreviousCounters(
			context.Background(), srv.Client(), srv.URL, accumulateGroupMatch(),
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(previous.Calls).To(ConsistOf(
			pkg.CounterValue{Bucket: "core", Outcome: "success", Value: 10},
			pkg.CounterValue{Bucket: "core", Outcome: "error", Value: 2},
		))
		Expect(previous.RateLimited).To(ConsistOf(
			pkg.CounterValue{Bucket: "core", Class: "unclassified", Value: 3},
		))
	})

	It("adds the previous values to this run's counters so the next push is cumulative", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(pushgatewayMetrics))
		}))
		DeferCleanup(srv.Close)

		reg := prometheus.NewRegistry()
		labels := pkg.GitHubAPILabels{
			Service: "github-dark-factory-agent", Credential: "test-accum", Cluster: "test-cluster",
		}
		rec := pkg.NewGitHubAPIRecorder(reg, labels)
		rec.AddCalls("core", "success", 1)
		rec.AddCalls("core", "error", 1)
		rec.AddRateLimited("core", "unclassified", 1)

		Expect(pkg.AccumulatePreviousCounters(
			context.Background(), srv.Client(), srv.URL, accumulateGroupMatch(), rec,
		)).To(Succeed())

		Expect(callsValue(rec, labels, "core", "success")).To(Equal(11.0))
		Expect(callsValue(rec, labels, "core", "error")).To(Equal(3.0))
		Expect(rateLimitedValue(rec, labels, "core", "unclassified")).To(Equal(4.0))
	})

	It(
		"returns an error when the pushgateway answers non-200 and leaves the counts unchanged",
		func() {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				}),
			)
			DeferCleanup(srv.Close)

			reg := prometheus.NewRegistry()
			labels := pkg.GitHubAPILabels{
				Service: "github-dark-factory-agent", Credential: "test-accum", Cluster: "test-cluster",
			}
			rec := pkg.NewGitHubAPIRecorder(reg, labels)
			rec.AddCalls("core", "success", 1)

			err := pkg.AccumulatePreviousCounters(
				context.Background(), srv.Client(), srv.URL, accumulateGroupMatch(), rec,
			)
			Expect(err).To(HaveOccurred())
			Expect(callsValue(rec, labels, "core", "success")).To(Equal(1.0))
		},
	)
})
