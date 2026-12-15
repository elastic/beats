// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build integration && linux

package browser

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/heartbeat/monitors/browser/synthexec"
)

// TestProjectMonitorReadOnlyFilesystem requires npm, a global Synthetics CLI,
// Chromium, and permission to create a private mount namespace.
func TestProjectMonitorReadOnlyFilesystem(t *testing.T) {
	const child = "BEATS_TEST_PROJECT_READONLY_MOUNT_NS"
	if os.Getenv(child) != "1" {
		unshare, err := exec.LookPath("unshare")
		if err != nil {
			t.Skip("unshare is required to create a private mount namespace")
		}
		args := []string{"--user", "--map-current-user", "--keep-caps", "--mount", "--propagation", "private"}
		//nolint:gosec // unshare comes from the test environment.
		if output, err := exec.CommandContext(t.Context(), unshare, append(args, "true")...).CombinedOutput(); err != nil {
			t.Skipf("cannot create a private mount namespace: %v\n%s", err, output)
		}
		exe, err := os.Executable()
		require.NoError(t, err, "find the test executable")
		//nolint:gosec // Re-run this test in the private mount namespace.
		cmd := exec.CommandContext(t.Context(), unshare, append(args, exe, "-test.run=^TestProjectMonitorReadOnlyFilesystem$", "-test.v")...)
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "run the project monitor in the mount namespace\n%s", output)
		return
	}

	require.NoError(t, logp.TestingSetup(), "enable monitor and npm logs")
	t.Setenv("TMPDIR", "/tmp")
	t.Setenv("ELASTIC_SYNTHETICS_OFFLINE", "false")
	t.Setenv("npm_config_bin_links", "true")
	t.Setenv("npm_config_offline", "true")
	t.Setenv("npm_config_cache", t.TempDir())
	// Make npm request execute permissions that the bundled CLI lacks.
	umask := unix.Umask(0022)
	t.Cleanup(func() { unix.Umask(umask) })

	globalRoot, err := exec.CommandContext(t.Context(), "npm", "root", "--global").Output()
	require.NoError(t, err, "find the installed Synthetics package")
	installed, err := filepath.EvalSymlinks(filepath.Join(strings.TrimSpace(string(globalRoot)), "@elastic", "synthetics"))
	require.NoError(t, err, "resolve the installed Synthetics package")

	prefix := t.TempDir()
	packageDir := filepath.Join(prefix, "lib", "node_modules", "@elastic", "synthetics")
	require.NoError(t, os.MkdirAll(filepath.Dir(packageDir), 0755), "create the bundled package directory")
	//nolint:gosec // Copy the installed test package so the test can set its permissions.
	output, err := exec.CommandContext(t.Context(), "cp", "-a", "--reflink=auto", installed, packageDir).CombinedOutput()
	require.NoError(t, err, "copy the installed Synthetics package\n%s", output)
	cli := filepath.Join(packageDir, "dist", "cli.js")
	require.NoError(t, os.Chmod(cli, 0750), "set executable permissions for the bundled CLI")
	binDir := filepath.Join(prefix, "bin")
	require.NoError(t, os.Mkdir(binDir, 0755), "create the bundled binary directory")
	require.NoError(t, os.Symlink(cli, filepath.Join(binDir, "elastic-synthetics")), "link the bundled CLI")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	require.NoError(t, unix.Mount(prefix, prefix, "", unix.MS_BIND, ""), "bind mount the bundled installation")
	t.Cleanup(func() { require.NoError(t, unix.Unmount(prefix, 0), "unmount the bundled installation") })
	require.NoError(t, unix.Mount("", prefix, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""), "make the installation read-only")
	t.Chdir(prefix)
	require.ErrorIs(t, os.Chmod(cli, 0755), unix.EROFS, "the filesystem must reject changes to the bundled CLI")

	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	journey, err := zw.Create("read-only.journey.js")
	require.NoError(t, err, "create the project journey")
	_, err = journey.Write([]byte(`const { journey, step, expect } = require('@elastic/synthetics');
journey('read-only project', ({ page }) => {
  step('load page content', async () => {
    await page.setContent('<h1>Project monitor</h1>');
    expect(await page.locator('h1').textContent()).toBe('Project monitor');
  });
});`))
	require.NoError(t, err, "write a browser step that imports Synthetics")
	require.NoError(t, zw.Close(), "finish the project archive")

	monitor, err := NewSourceJob(config.MustNewConfigFrom(mapstr.M{
		"type": "browser", "id": "read-only-project", "name": "read-only project", "timeout": "30s",
		"schedule": "@every 1m", "screenshots": "off", "throttling": false,
		"source": mapstr.M{"project": mapstr.M{"content": base64.StdEncoding.EncodeToString(archive.Bytes())}},
	}), logptest.NewTestingLogger(t, ""))
	require.NoError(t, err, "create the project monitor")
	t.Cleanup(func() { require.NoError(t, monitor.Close(), "close the project monitor") })

	var stepSucceeded, journeyEnded bool
	for jobs := monitor.jobs(); len(jobs) > 0; {
		event := &beat.Event{}
		jobs, err = jobs[0](event)
		require.NoError(t, err, "run the project monitor: %v", event.Fields)
		eventType, _ := event.Fields.GetValue("synthetics.type")
		switch eventType {
		case synthexec.StepEnd:
			status, err := event.Fields.GetValue("synthetics.step.status")
			require.NoError(t, err, "read the browser step status")
			require.Equal(t, "succeeded", status, "the browser step must pass")
			stepSucceeded = true
		case synthexec.JourneyEnd:
			journeyEnded = true
		}
	}
	require.Equal(t, "/tmp", filepath.Dir(monitor.Workdir()), "the extracted project must be in writable /tmp")
	require.True(t, stepSucceeded, "the monitor must report a successful browser step")
	require.True(t, journeyEnded, "the monitor must finish the journey")
}
