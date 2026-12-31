// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/bborbe/github-dark-factory-agent/pkg"
)

// recorderSeq keeps each test's service label unique so no two recorders share
// a series even though they each bind to a fresh registry.
var recorderSeq atomic.Int64

// freshLabels returns label values whose Service is unique per call.
func freshLabels() pkg.GitHubAPILabels {
	return pkg.GitHubAPILabels{
		Service:    fmt.Sprintf("test-service-%d", recorderSeq.Add(1)),
		Credential: "4309180",
		Cluster:    "nuke",
	}
}

// newRequest builds a GET request for url, failing the current spec on error.
func newRequest(url string) *http.Request {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	ExpectWithOffset(1, err).To(Succeed())
	return req
}

// newResponse builds a response with the given status and headers.
func newResponse(status int, headers map[string]string) *http.Response {
	h := http.Header{}
	for key, value := range headers {
		h.Set(key, value)
	}
	return &http.Response{StatusCode: status, Header: h}
}

// newResponseWithBody builds a response carrying headers and a readable body.
func newResponseWithBody(status int, headers map[string]string, body string) *http.Response {
	resp := newResponse(status, headers)
	resp.Body = io.NopCloser(strings.NewReader(body))
	return resp
}

// callsValue reads one github_api_calls_total series.
func callsValue(
	rec pkg.GitHubAPIRecorder,
	labels pkg.GitHubAPILabels,
	bucket, outcome string,
) float64 {
	return testutil.ToFloat64(
		pkg.GitHubAPICallsTotalForTest(rec).WithLabelValues(
			labels.Service, labels.Credential, bucket, outcome, labels.Cluster,
		),
	)
}

// rateLimitedValue reads one github_api_rate_limited_total series.
func rateLimitedValue(
	rec pkg.GitHubAPIRecorder,
	labels pkg.GitHubAPILabels,
	bucket, class string,
) float64 {
	return testutil.ToFloat64(
		pkg.GitHubAPIRateLimitedTotalForTest(rec).WithLabelValues(
			labels.Service, labels.Credential, bucket, class, labels.Cluster,
		),
	)
}

var _ = Describe("GitHubAPIRecorder", func() {
	var (
		reg    *prometheus.Registry
		labels pkg.GitHubAPILabels
		rec    pkg.GitHubAPIRecorder
	)

	BeforeEach(func() {
		reg = prometheus.NewRegistry()
		labels = freshLabels()
		rec = pkg.NewGitHubAPIRecorder(reg, labels)
	})

	It("pre-initializes every bounded series to zero", func() {
		calls, err := testutil.GatherAndCount(reg, "github_api_calls_total")
		Expect(err).To(Succeed())
		Expect(calls).To(Equal(6))

		rateLimited, err := testutil.GatherAndCount(reg, "github_api_rate_limited_total")
		Expect(err).To(Succeed())
		Expect(rateLimited).To(Equal(9))

		for _, bucket := range []string{
			pkg.GitHubAPIBucketCore,
			pkg.GitHubAPIBucketSearch,
			pkg.GitHubAPIBucketGraphQL,
		} {
			for _, outcome := range []string{"success", "error"} {
				Expect(callsValue(rec, labels, bucket, outcome)).To(Equal(0.0))
			}
			for _, class := range []string{
				pkg.GitHubAPIClassPrimary,
				pkg.GitHubAPIClassSecondary,
				pkg.GitHubAPIClassUnclassified,
			} {
				Expect(
					rateLimitedValue(rec, labels, bucket, class),
				).To(Equal(0.0))
			}
		}
	})

	It("derives the bucket from the request path, not the response header", func() {
		rec.Record(
			newRequest("https://api.github.com/search/issues"),
			newResponse(http.StatusOK, map[string]string{"X-RateLimit-Resource": "core"}),
			nil,
		)
		Expect(
			callsValue(rec, labels, pkg.GitHubAPIBucketSearch, "success"),
		).To(Equal(1.0))
		Expect(
			callsValue(rec, labels, pkg.GitHubAPIBucketCore, "success"),
		).To(Equal(0.0))
	})

	It("falls back to the CLUSTER env when the label is empty", func() {
		GinkgoT().Setenv("CLUSTER", "nuke-dev")

		reg := prometheus.NewRegistry()
		clusterLabels := freshLabels()
		clusterLabels.Cluster = ""
		rec := pkg.NewGitHubAPIRecorder(reg, clusterLabels)
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusOK, nil),
			nil,
		)

		families, err := reg.Gather()
		Expect(err).To(Succeed())

		found := false
		for _, family := range families {
			for _, metric := range family.Metric {
				for _, pair := range metric.Label {
					if pair.GetName() == "cluster" && pair.GetValue() == "nuke-dev" {
						found = true
					}
				}
			}
		}
		Expect(found).To(BeTrue())
	})

	It("never puts a token in a label value", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusOK, nil),
			nil,
		)

		allowed := map[string]bool{"4309180": true, "4290340": true, "pat": true}
		tokenPattern := regexp.MustCompile(`ghs_|ghp_|github_pat_`)

		families, err := reg.Gather()
		Expect(err).To(Succeed())
		for _, family := range families {
			for _, metric := range family.Metric {
				for _, pair := range metric.Label {
					value := pair.GetValue()
					Expect(tokenPattern.MatchString(value)).To(BeFalse())
					if pair.GetName() == "credential" {
						Expect(allowed).To(HaveKey(value))
					}
				}
			}
		}
	})

	It("registers the counters on the supplied registry", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusOK, nil),
			nil,
		)
		count := testutil.CollectAndCount(reg, "github_api_calls_total")
		Expect(count).To(BeNumerically(">", 0))
	})

	It("counts a 200 as success and not rate limited", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusOK, nil),
			nil,
		)
		Expect(callsValue(rec, labels, pkg.GitHubAPIBucketCore, "success")).To(Equal(1.0))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("counts a transport error as error and not rate limited", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			nil,
			errors.New("connection refused"),
		)
		Expect(callsValue(rec, labels, pkg.GitHubAPIBucketCore, "error")).To(Equal(1.0))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("counts a 429 as error and rate limited", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusTooManyRequests, nil),
			nil,
		)
		Expect(callsValue(rec, labels, pkg.GitHubAPIBucketCore, "error")).To(Equal(1.0))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassUnclassified),
		).To(Equal(1.0))
	})

	It("counts a 403 with exhausted quota as rate limited", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"}),
			nil,
		)
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassPrimary),
		).To(Equal(1.0))
	})

	It("counts a 403 with Retry-After as rate limited", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusForbidden, map[string]string{"Retry-After": "60"}),
			nil,
		)
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassSecondary),
		).To(Equal(1.0))
	})

	It("labels a primary rate limit with class primary", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponseWithBody(
				http.StatusTooManyRequests,
				map[string]string{"X-RateLimit-Remaining": "0"},
				`{"message":"API rate limit exceeded"}`,
			),
			nil,
		)
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassPrimary),
		).To(Equal(1.0))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassSecondary),
		).To(Equal(0.0))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("labels a secondary rate limit with class secondary", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponseWithBody(
				http.StatusTooManyRequests,
				map[string]string{"Retry-After": "1"},
				`{"message":"You have exceeded a secondary rate limit"}`,
			),
			nil,
		)
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassSecondary),
		).To(Equal(1.0))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassPrimary),
		).To(Equal(0.0))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("leaves the response body readable for the caller after classifying", func() {
		const body = `{"message":"API rate limit exceeded"}`
		resp := newResponseWithBody(
			http.StatusTooManyRequests,
			map[string]string{"X-RateLimit-Remaining": "0"},
			body,
		)
		rec.Record(newRequest("https://api.github.com/repos/o/r"), resp, nil)

		read, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(read)).To(Equal(body))
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassPrimary),
		).To(Equal(1.0))
	})

	It("does not count a 403 with quota remaining as rate limited", func() {
		rec.Record(
			newRequest("https://api.github.com/repos/o/r"),
			newResponse(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4999"}),
			nil,
		)
		Expect(
			rateLimitedValue(rec, labels, pkg.GitHubAPIBucketCore, pkg.GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("does not count a redirect hop to blob storage", func() {
		rec.Record(
			newRequest("https://pipelines.blob.core.windows.net/logs/1.txt"),
			newResponse(http.StatusOK, nil),
			nil,
		)
		for _, bucket := range []string{
			pkg.GitHubAPIBucketCore,
			pkg.GitHubAPIBucketSearch,
			pkg.GitHubAPIBucketGraphQL,
		} {
			Expect(callsValue(rec, labels, bucket, "success")).To(Equal(0.0))
		}
	})
})

var _ = Describe("GitHubAPIBucket", func() {
	DescribeTable("derives the bucket from the path",
		func(url, expected string) {
			Expect(pkg.GitHubAPIBucket(newRequest(url))).To(Equal(expected))
		},
		Entry("search issues", "https://api.github.com/search/issues", "search"),
		Entry("search code", "https://api.github.com/search/code", "search"),
		Entry("graphql", "https://api.github.com/graphql", "graphql"),
		Entry("repos", "https://api.github.com/repos/o/r", "core"),
		Entry("rate_limit", "https://api.github.com/rate_limit", "core"),
		Entry(
			"path merely containing search",
			"https://api.github.com/repos/o/search/contents",
			"core",
		),
		Entry("GHE search", "https://ghe.example.com/api/v3/search/issues", "search"),
		Entry("GHE graphql", "https://ghe.example.com/api/graphql", "graphql"),
	)
})

var _ = Describe("IsGitHubAPIRequest", func() {
	DescribeTable("reports whether the request spends GitHub quota",
		func(url string, expected bool) {
			Expect(pkg.IsGitHubAPIRequest(newRequest(url))).To(Equal(expected))
		},
		Entry("api.github.com", "https://api.github.com/repos/o/r", true),
		Entry("GHE /api/v3", "https://ghe.example.com/api/v3/repos/o/r", true),
		Entry("loopback", "http://127.0.0.1:1234/rate_limit", true),
		Entry("blob storage", "https://pipelines.blob.core.windows.net/logs/1.txt", false),
	)
})

var _ = Describe("IsGitHubRateLimited", func() {
	DescribeTable("reports whether the response is a rate-limit rejection",
		func(resp *http.Response, expected bool) {
			Expect(pkg.IsGitHubRateLimited(resp)).To(Equal(expected))
		},
		Entry("429", newResponse(http.StatusTooManyRequests, nil), true),
		Entry(
			"403 remaining zero",
			newResponse(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"}),
			true,
		),
		Entry(
			"403 retry-after",
			newResponse(http.StatusForbidden, map[string]string{"Retry-After": "60"}),
			true,
		),
		Entry(
			"403 remaining nonzero",
			newResponse(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4999"}),
			false,
		),
		Entry("200", newResponse(http.StatusOK, nil), false),
	)
})
