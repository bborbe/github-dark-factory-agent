// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/github-dark-factory-agent/pkg"
)

var _ = Describe("StampTaskIntoSpecFile", func() {
	const taskID = "b38997a4-7cee-48a3-8646-b65025da25b0"

	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "spec-stamp-*")
		Expect(err).To(BeNil())
	})

	AfterEach(func() {
		_ = os.RemoveAll(dir)
	})

	write := func(content string) string {
		path := filepath.Join(dir, "001-x.md")
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
		return path
	}

	It("inserts task: after the opening frontmatter delimiter", func() {
		path := write("---\nstatus: approved\n---\n\n# Spec\n")
		Expect(pkg.StampTaskIntoSpecFile(path, taskID)).To(Succeed())
		got, err := os.ReadFile(path)
		Expect(err).To(BeNil())
		Expect(string(got)).To(HavePrefix("---\ntask: " + taskID + "\nstatus: approved\n---"))
	})

	It("leaves an existing task key untouched", func() {
		path := write("---\nstatus: approved\ntask: existing-id\n---\n")
		Expect(pkg.StampTaskIntoSpecFile(path, taskID)).To(Succeed())
		got, err := os.ReadFile(path)
		Expect(err).To(BeNil())
		Expect(string(got)).To(ContainSubstring("task: existing-id"))
		Expect(string(got)).NotTo(ContainSubstring("task: " + taskID))
	})

	It("leaves a file with no frontmatter unchanged", func() {
		path := write("# just a heading\n")
		Expect(pkg.StampTaskIntoSpecFile(path, taskID)).To(Succeed())
		got, err := os.ReadFile(path)
		Expect(err).To(BeNil())
		Expect(string(got)).To(Equal("# just a heading\n"))
	})

	It("is idempotent", func() {
		path := write("---\nstatus: approved\n---\n")
		Expect(pkg.StampTaskIntoSpecFile(path, taskID)).To(Succeed())
		Expect(pkg.StampTaskIntoSpecFile(path, taskID)).To(Succeed())
		got, err := os.ReadFile(path)
		Expect(err).To(BeNil())
		Expect(strings.Count(string(got), "task: "+taskID)).To(Equal(1))
	})
})
