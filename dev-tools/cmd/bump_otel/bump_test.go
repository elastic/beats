// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const upstreamManifest = `dist:
  name: otelcol-contrib
extensions:
  - gomod: go.opentelemetry.io/collector/extension/memorylimiterextension v0.167.0
  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/extension/basicauthextension v0.167.0
  # - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/extension/asapauthextension v0.164.1 dependency issue
receivers:
  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v1.73.0
processors:
  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/processor/k8sattributesprocessor v1.6.0
  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/processor/transformprocessor v1.6.0
exporters:
  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/exporter/elasticsearchexporter v0.167.0
`

func testTargets(t *testing.T) targets {
	t.Helper()
	tg, err := newTargets("v0.167.0", []byte(upstreamManifest))
	require.NoError(t, err, "upstream manifest should parse")
	return tg
}

func TestNewTargets(t *testing.T) {
	tg := testTargets(t)
	assert.Equal(t, "v0.167.0", tg.CoreBeta, "core beta should come from v0.x core modules")
	assert.Equal(t, "v1.73.0", tg.CoreStable, "core stable should come from v1.x core modules")
	assert.Equal(t, "v0.167.0", tg.ContribBeta, "contrib should come from v0.x contrib modules")
	assert.NotContains(t, tg.Modules, contribModule+"/extension/asapauthextension", "commented-out entries should be ignored")

	_, err := newTargets("v0.167.0", []byte("extensions:\n  - gomod: example.com/other v1.0.0\n"))
	assert.Error(t, err, "a manifest without OTel modules should be rejected")
}

func TestCandidate(t *testing.T) {
	tg := testTargets(t)
	tests := []struct {
		name, path, current, want string
	}{
		{"listed upstream", coreModule + "/receiver/otlpreceiver", "v0.166.0", "v1.73.0"},
		{"graduated contrib listed upstream", contribModule + "/processor/transformprocessor", "v0.166.0", "v1.6.0"},
		{"core v0", coreModule + "/pdata/pprofile", "v0.166.0", "v0.167.0"},
		{"core v1", coreModule + "/component", "v1.72.0", "v1.73.0"},
		{"contrib v0", contribModule + "/internal/common", "v0.166.0", "v0.167.0"},
		{"contrib v1 not listed upstream", contribModule + "/pkg/other", "v1.5.0", ""},
		{"not OTel", "github.com/elastic/beats/v7", "v7.0.0", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tg.candidate(tc.path, tc.current), "unexpected candidate version")
		})
	}
}

// fakeResolver resolves queries from a fixed set of published versions.
type fakeResolver struct {
	published map[string][]string // module path -> versions, latest last
	queries   []string
}

func (f *fakeResolver) Resolve(queries []string) (map[string]string, error) {
	f.queries = append(f.queries, queries...)
	out := map[string]string{}
	for _, q := range queries {
		path, version, _ := strings.Cut(q, "@")
		versions := f.published[path]
		if len(versions) == 0 {
			continue
		}
		if version == "latest" {
			out[path] = versions[len(versions)-1]
			continue
		}
		for _, v := range versions {
			if v == version {
				out[path] = v
			}
		}
	}
	return out, nil
}

const testGoMod = `module github.com/elastic/beats/v7

go 1.27.4

require (
	github.com/open-telemetry/opentelemetry-collector-contrib/exporter/elasticsearchexporter v0.166.0
	github.com/open-telemetry/opentelemetry-collector-contrib/pkg/graduated v1.5.0
	go.opentelemetry.io/collector/component v1.72.0
	go.opentelemetry.io/collector/pdata/pprofile v0.166.0 // indirect
	go.opentelemetry.io/collector/pinned v0.160.0
	go.opentelemetry.io/collector/skipped v0.166.0
	go.opentelemetry.io/collector/newer v1.80.0
	go.opentelemetry.io/otel v1.40.0
)

replace go.opentelemetry.io/collector/pinned => go.opentelemetry.io/collector/pinned v0.160.0
`

const testManifest = `dist:
  name: beats-otel-collector

extensions:
  - gomod: go.opentelemetry.io/collector/extension/memorylimiterextension v0.166.0
  - gomod: github.com/elastic/beats/v7 v7.0.0-alpha
    import: github.com/elastic/beats/v7/x-pack/otel/extension/beatsauthextension
receivers:
  - gomod: go.opentelemetry.io/collector/receiver/otlpreceiver v0.166.0
  - gomod: go.opentelemetry.io/collector/pinned v0.160.0
processors:
  - gomod: github.com/open-telemetry/opentelemetry-collector-contrib/processor/k8sattributesprocessor v1.5.0
`

const testMakefile = `# This version is used to build the OpenTelemetry Collector distribution.
OCB_VERSION ?= v0.166.0

include $(ES_BEATS)/dev-tools/make/mage.mk
`

func writeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{goModPath: testGoMod, manifestPath: testManifest, makefilePath: testMakefile}
	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "creating test directory")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644), "writing test file")
	}
	return dir
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err, "reading %s", name)
	return string(data)
}

func TestBump(t *testing.T) {
	dir := writeRepo(t)
	r := &fakeResolver{published: map[string][]string{
		contribModule + "/exporter/elasticsearchexporter": {"v0.166.0", "v0.167.0"},
		contribModule + "/pkg/graduated":                  {"v1.5.0", "v1.6.0"},
		coreModule + "/component":                         {"v1.72.0", "v1.73.0"},
		coreModule + "/pdata/pprofile":                    {"v0.166.0", "v0.167.0"},
		// Graduated to v1.x in this release, so v0.167.0 was never published.
		coreModule + "/skipped": {"v0.166.0", "v1.73.0"},
		// Replaced in go.mod, so it must stay pinned even though newer versions exist.
		coreModule + "/pinned": {"v0.160.0", "v0.167.0"},
	}}

	changes, err := bump(dir, testTargets(t), r)
	require.NoError(t, err, "bump should succeed")

	goMod := readFile(t, dir, goModPath)
	assert.Contains(t, goMod, "go.opentelemetry.io/collector/component v1.73.0\n", "core v1 should be bumped")
	assert.Contains(t, goMod, "go.opentelemetry.io/collector/pdata/pprofile v0.167.0 // indirect", "indirect core v0 should be bumped and stay indirect")
	assert.Contains(t, goMod, "elasticsearchexporter v0.167.0", "contrib v0 should be bumped")
	assert.Contains(t, goMod, "pkg/graduated v1.6.0", "unlisted contrib v1 should move to its latest version")
	assert.Contains(t, goMod, "go.opentelemetry.io/collector/skipped v1.73.0", "an unpublished candidate should fall back to the latest version")
	assert.Contains(t, goMod, "go.opentelemetry.io/collector/pinned v0.160.0\n", "replaced modules should be left alone")
	assert.Contains(t, goMod, "go.opentelemetry.io/collector/newer v1.80.0", "versions should never move backwards")
	assert.Contains(t, goMod, "go.opentelemetry.io/otel v1.40.0", "non-collector modules should be left alone")

	manifest := readFile(t, dir, manifestPath)
	assert.Contains(t, manifest, "memorylimiterextension v0.167.0\n", "manifest core v0 module should be bumped")
	assert.Contains(t, manifest, "otlpreceiver v1.73.0\n", "manifest module graduated upstream should take the upstream version")
	assert.Contains(t, manifest, "k8sattributesprocessor v1.6.0\n", "manifest contrib v1 module should take the upstream version")
	assert.Contains(t, manifest, "github.com/elastic/beats/v7 v7.0.0-alpha\n", "non-OTel manifest entries should be left alone")
	assert.Contains(t, manifest, "go.opentelemetry.io/collector/pinned v0.160.0\n", "modules replaced in go.mod should be left alone in the manifest")

	assert.Contains(t, readFile(t, dir, makefilePath), "OCB_VERSION ?= v0.167.0\n", "OCB_VERSION should be bumped")

	assert.Len(t, changes, 9, "unexpected number of changes: %+v", changes)
	assert.NotContains(t, r.queries, contribModule+"/processor/k8sattributesprocessor@v1.6.0", "versions listed upstream should not need a lookup")

	// A second run finds nothing to do.
	changes, err = bump(dir, testTargets(t), r)
	require.NoError(t, err, "second bump should succeed")
	assert.Empty(t, changes, "second bump should be a no-op")
}

func TestBumpWithoutOptionalFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, goModPath), []byte(testGoMod), 0o644), "writing go.mod")

	// With nothing published, only modules listed upstream can be bumped.
	changes, err := bump(dir, testTargets(t), &fakeResolver{})
	require.NoError(t, err, "missing manifest and Makefile should not be an error")
	assert.Equal(t, []change{{goModPath, contribModule + "/exporter/elasticsearchexporter", "v0.166.0", "v0.167.0"}}, changes,
		"only the module listed upstream should change")
}

func TestRewriteOCBVersion(t *testing.T) {
	out, c, ok := rewriteOCBVersion([]byte(testMakefile), "v0.167.0")
	require.True(t, ok, "OCB_VERSION should be updated")
	assert.Equal(t, strings.Replace(testMakefile, "v0.166.0", "v0.167.0", 1), string(out), "only the version should change")
	assert.Equal(t, change{makefilePath, "OCB_VERSION", "v0.166.0", "v0.167.0"}, c, "unexpected change record")

	_, _, ok = rewriteOCBVersion([]byte(testMakefile), "v0.166.0")
	assert.False(t, ok, "an equal version should not be rewritten")
}

func TestParseGoListOutput(t *testing.T) {
	out := `{
	"Path": "go.opentelemetry.io/collector/component",
	"Version": "v1.73.0"
}
{
	"Path": "go.opentelemetry.io/collector/missing",
	"Error": {"Err": "unknown revision"}
}
`
	got, err := parseGoListOutput([]byte(out))
	require.NoError(t, err, "output should parse")
	assert.Equal(t, map[string]string{"go.opentelemetry.io/collector/component": "v1.73.0"}, got, "errors should be omitted")
}
