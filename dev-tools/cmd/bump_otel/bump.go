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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

const (
	coreModule    = "go.opentelemetry.io/collector"
	contribModule = "github.com/open-telemetry/opentelemetry-collector-contrib"
)

var (
	// Matches an OCB manifest entry such as
	// "  - gomod: go.opentelemetry.io/collector/receiver/nopreceiver v0.166.0".
	// Commented-out entries do not match.
	gomodLinePattern = regexp.MustCompile(`^(\s*-\s*gomod:\s*)(\S+)(\s+)(\S+)(.*)$`)
	ocbVersionLine   = regexp.MustCompile(`(?m)^(OCB_VERSION\s*\?=\s*)(\S+)`)
)

// resolver looks up module versions. Each query is "path@version" or
// "path@latest"; the result maps each module path that resolved to its version.
type resolver interface {
	Resolve(queries []string) (map[string]string, error)
}

// targets are the versions shipped by one upstream Collector release.
type targets struct {
	Release     string
	CoreBeta    string // v0.x core modules
	CoreStable  string // v1.x core modules
	ContribBeta string // v0.x contrib modules
	// Modules are the exact versions of the components listed in the upstream
	// otelcol-contrib manifest.
	Modules map[string]string
}

// change records one version bump in one file.
type change struct {
	File, Module, From, To string
}

func isCore(path string) bool {
	return path == coreModule || strings.HasPrefix(path, coreModule+"/")
}

func isContrib(path string) bool {
	return path == contribModule || strings.HasPrefix(path, contribModule+"/")
}

func isOTel(path string) bool {
	return isCore(path) || isContrib(path)
}

// parseManifestModules returns the module versions listed in an OCB manifest.
func parseManifestModules(manifest []byte) map[string]string {
	modules := map[string]string{}
	for line := range strings.SplitSeq(string(manifest), "\n") {
		if m := gomodLinePattern.FindStringSubmatch(line); m != nil {
			modules[m[2]] = m[4]
		}
	}
	return modules
}

// newTargets derives the release versions from the upstream otelcol-contrib
// manifest.
func newTargets(release string, upstreamManifest []byte) (targets, error) {
	t := targets{Release: release, Modules: map[string]string{}}
	maxOf := func(cur, v string) string {
		if cur == "" || semver.Compare(v, cur) > 0 {
			return v
		}
		return cur
	}
	for path, v := range parseManifestModules(upstreamManifest) {
		if !isOTel(path) || !semver.IsValid(v) {
			continue
		}
		t.Modules[path] = v
		switch major := semver.Major(v); {
		case isCore(path) && major == "v0":
			t.CoreBeta = maxOf(t.CoreBeta, v)
		case isCore(path) && major == "v1":
			t.CoreStable = maxOf(t.CoreStable, v)
		case isContrib(path) && major == "v0":
			t.ContribBeta = maxOf(t.ContribBeta, v)
		}
	}
	if t.CoreBeta == "" || t.CoreStable == "" || t.ContribBeta == "" {
		return t, fmt.Errorf("upstream manifest for %s lacks core v0, core v1 or contrib v0 modules", release)
	}
	return t, nil
}

// candidate returns the version a module should move to, or "" if the release
// does not determine it.
func (t targets) candidate(path, current string) string {
	if v, ok := t.Modules[path]; ok {
		return v
	}
	switch major := semver.Major(current); {
	case isCore(path) && major == "v0":
		return t.CoreBeta
	case isCore(path) && major == "v1":
		return t.CoreStable
	case isContrib(path) && major == "v0":
		return t.ContribBeta
	}
	return ""
}

// bump updates go.mod, the OCB manifest and the Makefile under dir to the
// release versions. It only ever moves a version forward.
func bump(dir string, t targets, r resolver) ([]change, error) {
	goModFile := filepath.Join(dir, goModPath)
	goModData, err := os.ReadFile(goModFile)
	if err != nil {
		return nil, err
	}
	mod, err := modfile.Parse(goModFile, goModData, nil)
	if err != nil {
		return nil, err
	}
	manifestFile := filepath.Join(dir, manifestPath)
	manifest, err := readOptional(manifestFile)
	if err != nil {
		return nil, err
	}

	// Modules with a replace directive are pinned on purpose.
	replaced := map[string]bool{}
	for _, rep := range mod.Replace {
		replaced[rep.Old.Path] = true
	}
	current := map[string]string{}
	for _, req := range mod.Require {
		if isOTel(req.Mod.Path) && !replaced[req.Mod.Path] {
			current[req.Mod.Path] = req.Mod.Version
		}
	}
	for path, v := range parseManifestModules(manifest) {
		if _, ok := current[path]; !ok && isOTel(path) && !replaced[path] {
			current[path] = v
		}
	}

	versions, err := resolveTargets(t, current, r)
	if err != nil {
		return nil, err
	}

	var changes []change
	newer := func(path, from string) (string, bool) {
		to, ok := versions[path]
		return to, ok && semver.Compare(to, from) > 0
	}

	modChanged := false
	for _, req := range mod.Require {
		path, from := req.Mod.Path, req.Mod.Version
		if _, tracked := current[path]; !tracked {
			continue
		}
		if to, ok := newer(path, from); ok {
			if err := mod.AddRequire(path, to); err != nil {
				return nil, err
			}
			changes = append(changes, change{goModPath, path, from, to})
			modChanged = true
		}
	}
	if modChanged {
		out, err := mod.Format()
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(goModFile, out, 0o644); err != nil { //nolint:gosec // dir is the operator's own -dir flag
			return nil, err
		}
	}

	if manifest != nil {
		out, manifestChanges := rewriteManifest(manifest, newer)
		if len(manifestChanges) > 0 {
			if err := os.WriteFile(manifestFile, out, 0o644); err != nil {
				return nil, err
			}
			changes = append(changes, manifestChanges...)
		}
	}

	makefileFile := filepath.Join(dir, makefilePath)
	makefile, err := readOptional(makefileFile)
	if err != nil {
		return nil, err
	}
	if makefile != nil {
		if out, c, ok := rewriteOCBVersion(makefile, t.CoreBeta); ok {
			if err := os.WriteFile(makefileFile, out, 0o644); err != nil {
				return nil, err
			}
			changes = append(changes, c)
		}
	}

	sort.SliceStable(changes, func(i, j int) bool {
		if changes[i].File != changes[j].File {
			return changes[i].File < changes[j].File
		}
		return changes[i].Module < changes[j].Module
	})
	return changes, nil
}

// resolveTargets picks the target version of each module. Versions listed in
// the upstream manifest are used as is. Others are checked against the module
// proxy, because a module may skip a release number, for example when it
// graduates to v1.x; those fall back to the module's latest version.
func resolveTargets(t targets, current map[string]string, r resolver) (map[string]string, error) {
	versions := map[string]string{}
	var queries []string
	for path, cur := range current {
		c := t.candidate(path, cur)
		switch {
		case c == "":
		case t.Modules[path] == c:
			versions[path] = c
			continue
		default:
			queries = append(queries, path+"@"+c)
		}
	}
	sort.Strings(queries)
	found, err := r.Resolve(queries)
	if err != nil {
		return nil, err
	}

	var latest []string
	for path := range current {
		if _, ok := versions[path]; ok {
			continue
		}
		if v, ok := found[path]; ok {
			versions[path] = v
			continue
		}
		latest = append(latest, path+"@latest")
	}
	sort.Strings(latest)
	found, err = r.Resolve(latest)
	if err != nil {
		return nil, err
	}
	for _, q := range latest {
		path := strings.TrimSuffix(q, "@latest")
		if v, ok := found[path]; ok {
			versions[path] = v
		} else {
			fmt.Fprintf(os.Stderr, "warning: cannot resolve a version for %s, keeping %s\n", path, current[path])
		}
	}
	return versions, nil
}

// rewriteManifest updates the OTel module versions in an OCB manifest.
func rewriteManifest(manifest []byte, newer func(path, from string) (string, bool)) ([]byte, []change) {
	var changes []change
	lines := strings.Split(string(manifest), "\n")
	for i, line := range lines {
		m := gomodLinePattern.FindStringSubmatch(line)
		if m == nil || !isOTel(m[2]) {
			continue
		}
		if to, ok := newer(m[2], m[4]); ok {
			lines[i] = m[1] + m[2] + m[3] + to + m[5]
			changes = append(changes, change{manifestPath, m[2], m[4], to})
		}
	}
	return []byte(strings.Join(lines, "\n")), changes
}

// rewriteOCBVersion sets OCB_VERSION, the builder version, to the core v0.x
// version, if that is newer.
func rewriteOCBVersion(makefile []byte, coreBeta string) ([]byte, change, bool) {
	m := ocbVersionLine.FindSubmatchIndex(makefile)
	if m == nil {
		return nil, change{}, false
	}
	from := string(makefile[m[4]:m[5]])
	if semver.Compare(coreBeta, from) <= 0 {
		return nil, change{}, false
	}
	out := append(append(append([]byte{}, makefile[:m[4]]...), coreBeta...), makefile[m[5]:]...)
	return out, change{makefilePath, "OCB_VERSION", from, coreBeta}, true
}

func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// summary renders the changes as Markdown, for the pull request description.
func summary(t targets, changes []change) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Updates the OpenTelemetry Collector dependencies to release [%s](https://github.com/%s/releases/tag/%s):\n\n", t.Release, releasesRepo, t.Release)
	fmt.Fprintf(&b, "- core [%s/%s](https://github.com/open-telemetry/opentelemetry-collector/releases/tag/%s)\n", t.CoreStable, t.CoreBeta, t.CoreBeta)
	fmt.Fprintf(&b, "- contrib [%s](https://github.com/open-telemetry/opentelemetry-collector-contrib/releases/tag/%s)\n", t.ContribBeta, t.ContribBeta)
	if len(changes) == 0 {
		return b.String()
	}
	b.WriteString("\n<details><summary>Updated versions</summary>\n\n| File | Module | From | To |\n| --- | --- | --- | --- |\n")
	for _, c := range changes {
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s |\n", c.File, c.Module, c.From, c.To)
	}
	b.WriteString("\n`go mod tidy` and `make notice` may update further modules.\n</details>\n")
	return b.String()
}
