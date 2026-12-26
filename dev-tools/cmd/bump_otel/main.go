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

// Command bump_otel updates the OpenTelemetry Collector dependencies of the
// Beats repository to an upstream Collector release.
//
// It rewrites the core and contrib modules in go.mod, the versions in the
// beats-otel-collector OCB manifest and OCB_VERSION in x-pack/otel/Makefile.
// It does not run `go mod tidy` or regenerate NOTICE.txt: run `make notice`
// afterwards.
//
// Usage, from the repository root:
//
//	go run ./dev-tools/cmd/bump_otel [-release v0.167.0]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	releasesRepo = "open-telemetry/opentelemetry-collector-releases"
	// The otelcol-contrib distribution lists every core and contrib component
	// at the version shipped in a release, including components that have
	// graduated to v1.x and no longer follow the v0.x release number.
	upstreamManifestPath = "distributions/otelcol-contrib/manifest.yaml"

	goModPath    = "go.mod"
	manifestPath = "x-pack/otel/distributions/beats-otel-collector/manifest.yaml"
	makefilePath = "x-pack/otel/Makefile"
)

func main() {
	release := flag.String("release", "", "OpenTelemetry Collector release tag, e.g. v0.167.0 (default: latest release)")
	dir := flag.String("dir", ".", "root of the Beats repository")
	summaryPath := flag.String("summary", "", "write a Markdown summary of the changes to this file")
	flag.Parse()

	if err := run(context.Background(), *release, *dir, *summaryPath); err != nil {
		fmt.Fprintf(os.Stderr, "bump_otel: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, release, dir, summaryPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	client := &http.Client{Timeout: time.Minute}
	if release == "" {
		var err error
		if release, err = latestRelease(ctx, client); err != nil {
			return fmt.Errorf("resolving latest release: %w", err)
		}
	}
	fmt.Fprintf(os.Stdout, "Target OpenTelemetry Collector release: %s\n", release)

	upstream, err := fetch(ctx, client, fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s", releasesRepo, release, upstreamManifestPath))
	if err != nil {
		return fmt.Errorf("fetching upstream manifest: %w", err)
	}
	t, err := newTargets(release, upstream)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "Core %s/%s, contrib %s\n", t.CoreStable, t.CoreBeta, t.ContribBeta)

	changes, err := bump(dir, t, goListResolver{ctx: ctx, dir: dir})
	if err != nil {
		return err
	}
	for _, c := range changes {
		fmt.Fprintf(os.Stdout, "%s: %s %s -> %s\n", c.File, c.Module, c.From, c.To)
	}
	if len(changes) == 0 {
		fmt.Fprintln(os.Stdout, "Already up to date")
	}

	if summaryPath != "" {
		if err := os.WriteFile(summaryPath, []byte(summary(t, changes)), 0o644); err != nil {
			return err
		}
	}
	return writeGitHubOutputs(t, len(changes) > 0)
}

func latestRelease(ctx context.Context, client *http.Client) (string, error) {
	body, err := fetch(ctx, client, fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", releasesRepo))
	if err != nil {
		return "", err
	}
	var r struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", err
	}
	if r.TagName == "" {
		return "", errors.New("latest release has no tag")
	}
	return r.TagName, nil
}

func fetch(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// Authenticated GitHub API requests avoid the low anonymous rate limit on
	// shared CI runners.
	if token := os.Getenv("GITHUB_TOKEN"); token != "" && strings.HasPrefix(url, "https://api.github.com/") {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// goListResolver checks module versions against the Go module proxy.
type goListResolver struct {
	ctx context.Context
	dir string
}

func (r goListResolver) Resolve(queries []string) (map[string]string, error) {
	if len(queries) == 0 {
		return map[string]string{}, nil
	}
	args := append([]string{"list", "-m", "-e", "-json"}, queries...)
	cmd := exec.CommandContext(r.ctx, "go", args...)
	cmd.Dir = r.dir
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -m: %w", err)
	}
	return parseGoListOutput(out)
}

// parseGoListOutput returns the resolved version of each module in the output
// of `go list -m -e -json`, omitting modules that failed to resolve.
func parseGoListOutput(out []byte) (map[string]string, error) {
	resolved := map[string]string{}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var m struct {
			Path    string
			Version string
			Error   *struct{ Err string }
		}
		if err := dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("decoding go list output: %w", err)
		}
		if m.Error != nil || m.Version == "" {
			continue
		}
		resolved[m.Path] = m.Version
	}
	return resolved, nil
}

func writeGitHubOutputs(t targets, changed bool) error {
	path := os.Getenv("GITHUB_OUTPUT")
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644) //nolint:gosec // GITHUB_OUTPUT is set by the Actions runner
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "changed=%t\nrelease=%s\ncore_beta=%s\ncore_stable=%s\ncontrib=%s\n",
		changed, t.Release, t.CoreBeta, t.CoreStable, t.ContribBeta)
	return err
}
