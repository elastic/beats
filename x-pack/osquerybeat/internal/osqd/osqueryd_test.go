// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package osqd

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/elastic/beats/v7/libbeat/common"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/fileutil"

	"github.com/gofrs/uuid/v5"
	"github.com/google/go-cmp/cmp"
)

func TestNew(t *testing.T) {

	socketPath := "/var/run/foobar"

	extensionsTimeout := 5
	configurationRefreshIntervalSecs := 12
	configPluginName := "config_plugin_test"
	loggerPluginName := "logger_plugin_test"

	osq, err := New(
		socketPath,
		WithExtensionsTimeout(extensionsTimeout),
		WithConfigRefresh(configurationRefreshIntervalSecs),
		WithConfigPlugin(configPluginName),
		WithLoggerPlugin(loggerPluginName),
	)
	if err != nil {
		t.Fatal(err)
	}

	diff := cmp.Diff(extensionsTimeout, osq.extensionsTimeout)
	if diff != "" {
		t.Error(diff)
	}

	diff = cmp.Diff(configurationRefreshIntervalSecs, osq.configRefreshInterval)
	if diff != "" {
		t.Error(diff)
	}
	diff = cmp.Diff(configPluginName, osq.configPlugin)
	if diff != "" {
		t.Error(diff)
	}

	diff = cmp.Diff(loggerPluginName, osq.loggerPlugin)
	if diff != "" {
		t.Error(diff)
	}
}

func TestVerifyAutoloadFileMissing(t *testing.T) {
	dir := uuid.Must(uuid.NewV4()).String()
	extensionAutoloadPath := filepath.Join(dir, osqueryAutoload)
	mandatoryExtensionPath := filepath.Join(dir, extensionName)
	err := verifyAutoloadFile(extensionAutoloadPath, mandatoryExtensionPath)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected error: %v, got: %v", os.ErrNotExist, err)
	}
}

// TestPrepareAutoloadFile tests possibly different states of the osquery.autoload file and that it is restored into the workable state
func TestPrepareAutoloadFile(t *testing.T) {
	validLogger := logp.NewLogger("osqueryd_test")

	// Prepare the directory with extension
	dir := t.TempDir()
	mandatoryExtensionPath := filepath.Join(dir, extensionName)

	// Write fake extension file for testing
	err := os.WriteFile(mandatoryExtensionPath, nil, 0600)
	if err != nil {
		t.Fatal(err)
	}

	randomContent := func(sz int) []byte {
		b, err := common.RandomBytes(sz)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	tests := []struct {
		Name        string
		FileContent []byte
	}{
		{
			Name:        "Empty file",
			FileContent: nil,
		},
		{
			Name:        "File with mandatory extension",
			FileContent: []byte(mandatoryExtensionPath),
		},
		{
			Name:        "Missing mandatory extension, should restore the file",
			FileContent: []byte(filepath.Join(dir, "foobar.ext")),
		},
		{
			Name:        "User extension path doesn't exists",
			FileContent: []byte(mandatoryExtensionPath + "\n" + filepath.Join(dir, "foobar.ext")),
		},
		{
			Name:        "Random garbage",
			FileContent: randomContent(1234),
		},
	}

	for _, tc := range tests {
		t.Run(tc.Name, func(t *testing.T) {

			// Setup
			extensionAutoloadPath := filepath.Join(t.TempDir(), osqueryAutoload)

			err = os.WriteFile(extensionAutoloadPath, tc.FileContent, 0600)
			if err != nil {
				t.Fatal(err)
			}

			err = prepareAutoloadFile(extensionAutoloadPath, mandatoryExtensionPath, validLogger)
			if err != nil {
				t.Fatal(err)
			}

			// Check the content, should have our mandatory extension and possibly the other extension paths with each extension existing on the disk
			f, err := os.Open(extensionAutoloadPath)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			scanner := bufio.NewScanner(f)
			for i := 0; scanner.Scan(); i++ {
				line := scanner.Text()
				if i == 0 {
					if line != mandatoryExtensionPath {
						t.Fatalf("expected the fist line of the file to be: %v , got: %v", mandatoryExtensionPath, line)
					}
				}
				// Check that it is a valid path to the file on the disk
				ok, err := fileutil.FileExists(line)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					t.Fatalf("expected to have only valid paths to the extensions files that exists, got: %v", line)
				}
			}

			err = scanner.Err()
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGetEnabledDisabledTables(t *testing.T) {

	tests := []struct {
		name             string
		flags            Flags
		expectedEnabled  []string
		expectedDisabled []string
	}{
		{
			name:             "default",
			expectedEnabled:  []string{},
			expectedDisabled: defaultDisabledTables,
		},
		{
			name: "enable all",
			flags: map[string]interface{}{
				"enable_tables": "curl,carves",
			},
			expectedEnabled:  []string{},
			expectedDisabled: []string{},
		},
		{
			name: "enable curl",
			flags: map[string]interface{}{
				"enable_tables": "curl",
			},
			expectedEnabled:  []string{},
			expectedDisabled: []string{"carves"},
		},
		{
			name: "enable curl and carves",
			flags: map[string]interface{}{
				"enable_tables": "curl, carves",
			},
			expectedEnabled:  []string{},
			expectedDisabled: []string{},
		},
		{
			name: "enable os_info",
			flags: map[string]interface{}{
				"enable_tables": "os_info",
			},
			expectedEnabled:  []string{"os_info"},
			expectedDisabled: defaultDisabledTables,
		},
		{
			name: "disable os_info",
			flags: map[string]interface{}{
				"disable_tables": "os_info",
			},
			expectedEnabled:  []string{},
			expectedDisabled: append(defaultDisabledTables, "os_info"),
		},
		{
			name: "disable curl os_info",
			flags: map[string]interface{}{
				"disable_tables": "curl, os_info",
			},
			expectedEnabled:  []string{},
			expectedDisabled: append(defaultDisabledTables, "os_info"),
		},
		{
			name: "disable curl os_info, enable os_info",
			flags: map[string]interface{}{
				"disable_tables": "curl, os_info",
				"enable_tables":  "os_info",
			},
			expectedEnabled:  []string{},
			expectedDisabled: defaultDisabledTables,
		},
	}

<<<<<<< HEAD
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			enabled, disabled := getEnabledDisabledTables(tc.flags)
			diff := cmp.Diff(tc.expectedEnabled, enabled)
			if diff != "" {
				t.Error(diff)
			}
			diff = cmp.Diff(tc.expectedDisabled, disabled)
			if diff != "" {
				t.Error(diff)
			}
		})
=======
	dir := t.TempDir()

	okExt := filepath.Join(dir, "good.ext")
	if err := os.WriteFile(okExt, nil, 0700); err != nil {
		t.Fatal(err)
	}
	// Non-executable extension binary: skipped.
	nonExec := filepath.Join(dir, "noexec.ext")
	if err := os.WriteFile(nonExec, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Wrong suffix: ignored (not counted as an extension at all).
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	// Nested dir: ignored.
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}

	results := ResolveExtensions([]string{dir, "relative/dir", filepath.Join(dir, "missing")})
	if len(results) != 3 {
		t.Fatalf("expected 3 entry results, got %d: %+v", len(results), results)
	}

	// First entry (directory): one loaded (good.ext), one skipped (noexec.ext).
	first := results[0]
	if first.Error != "" {
		t.Fatalf("unexpected entry error: %v", first.Error)
	}
	if len(first.Loaded) != 1 || first.Loaded[0] != okExt {
		t.Fatalf("expected only %q loaded, got %v", okExt, first.Loaded)
	}
	if len(first.Skipped) != 1 || first.Skipped[0].Path != nonExec {
		t.Fatalf("expected %q skipped, got %v", nonExec, first.Skipped)
	}

	// Relative path is rejected.
	if results[1].Error == "" {
		t.Fatalf("expected error for relative path")
	}
	// Missing literal path is rejected.
	if results[2].Error == "" {
		t.Fatalf("expected error for missing path")
	}
}

// TestResolveExtensionsFile verifies a literal file entry is autoloaded directly
// (no suffix filter) and a missing file entry is an error.
func TestResolveExtensionsFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-based pre-check differs on windows")
	}

	dir := t.TempDir()
	// No .ext suffix on purpose: an explicit file is loaded regardless of suffix.
	file := filepath.Join(dir, "myextension")
	if err := os.WriteFile(file, nil, 0700); err != nil {
		t.Fatal(err)
	}

	results := ResolveExtensions([]string{file})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("unexpected results: %+v", results)
	}
	if len(results[0].Loaded) != 1 || results[0].Loaded[0] != file {
		t.Fatalf("expected %q loaded, got %v", file, results[0].Loaded)
	}
}

// TestResolveExtensionsGlob verifies a glob pattern resolves to matching files,
// skipping invalid matches.
func TestResolveExtensionsGlob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-based pre-check differs on windows")
	}

	dir := t.TempDir()
	a := filepath.Join(dir, "a.ext")
	b := filepath.Join(dir, "b.ext")
	if err := os.WriteFile(a, nil, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, nil, 0600); err != nil { // non-executable -> skipped
		t.Fatal(err)
	}
	// Does not match the pattern.
	if err := os.WriteFile(filepath.Join(dir, "c.so"), nil, 0700); err != nil {
		t.Fatal(err)
	}

	results := ResolveExtensions([]string{filepath.Join(dir, "*.ext")})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("unexpected results: %+v", results)
	}
	if len(results[0].Loaded) != 1 || results[0].Loaded[0] != a {
		t.Fatalf("expected %q loaded, got %v", a, results[0].Loaded)
	}
	if len(results[0].Skipped) != 1 || results[0].Skipped[0].Path != b {
		t.Fatalf("expected %q skipped, got %v", b, results[0].Skipped)
	}
}

// TestCollectExtensionBinaries verifies resolved entries are flattened into the
// ordered list of valid binary paths used for the autoload file, deduplicating
// overlapping entries.
func TestCollectExtensionBinaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-based pre-check differs on windows")
	}

	dir := t.TempDir()
	a := filepath.Join(dir, "a.ext")
	b := filepath.Join(dir, "b.ext")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, nil, 0700); err != nil {
			t.Fatal(err)
		}
	}

	q := &OSQueryD{log: logptest.NewTestingLogger(t, "osqueryd_test")}
	// Directory entry plus an overlapping explicit file entry: a is not duplicated.
	got := q.collectExtensionBinaries([]string{dir, a})
	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("unexpected collected binaries: %v", got)
	}
}

// TestSetExtensionsTimeoutReset verifies that a configured extensions_timeout
// override is applied and that removing the override (timeout <= 0) reverts to
// the construction-time default instead of keeping the stale value.
func TestSetExtensionsTimeoutReset(t *testing.T) {
	baseTimeout := 5

	osq, err := newOsqueryD("/var/run/foobar", WithExtensionsTimeout(baseTimeout))
	if err != nil {
		t.Fatal(err)
	}

	osq.SetExtensions(nil, 30, nil)
	if diff := cmp.Diff(30, osq.getExtensionsTimeout()); diff != "" {
		t.Error(diff)
	}

	// Removing the override reverts to the base timeout.
	osq.SetExtensions(nil, 0, nil)
	if diff := cmp.Diff(baseTimeout, osq.getExtensionsTimeout()); diff != "" {
		t.Error(diff)
	}
}

// TestResolveExtensionsSymlink verifies symlinks are rejected everywhere: as a
// literal entry, as a directory scan candidate, and as a glob match.
func TestResolveExtensionsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on windows")
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "real.ext")
	if err := os.WriteFile(target, nil, 0700); err != nil {
		t.Fatal(err)
	}

	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "link.ext")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	// Literal symlink entry: entry-level error.
	results := ResolveExtensions([]string{link})
	if len(results) != 1 || results[0].Error == "" {
		t.Fatalf("expected entry error for literal symlink, got: %+v", results)
	}

	// Directory scan: symlink candidate is recorded as skipped, not followed.
	results = ResolveExtensions([]string{linkDir})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("unexpected results for dir scan: %+v", results)
	}
	if len(results[0].Loaded) != 0 {
		t.Fatalf("expected no loaded binaries, got %v", results[0].Loaded)
	}
	if len(results[0].Skipped) != 1 || results[0].Skipped[0].Path != link {
		t.Fatalf("expected %q skipped, got %v", link, results[0].Skipped)
	}

	// Glob match: symlink is recorded as skipped.
	results = ResolveExtensions([]string{filepath.Join(linkDir, "*.ext")})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("unexpected results for glob: %+v", results)
	}
	if len(results[0].Loaded) != 0 || len(results[0].Skipped) != 1 {
		t.Fatalf("expected only a skip for the symlink glob match, got: %+v", results[0])
	}
}

// TestArgsExtensionsRequire verifies the configured required extension names are
// rendered into the osqueryd extensions_require flag.
func TestArgsExtensionsRequire(t *testing.T) {
	osq, err := newOsqueryD("/var/run/foobar", WithLogger(logptest.NewTestingLogger(t, "osqueryd_test")))
	if err != nil {
		t.Fatal(err)
	}

	osq.SetExtensions(nil, 0, []string{"ext_one", "ext_two"})

	args := osq.args(nil)
	want := "--extensions_require=ext_one,ext_two"
	found := slices.Contains(args, want)
	if !found {
		t.Fatalf("expected %q in osqueryd args, got: %v", want, args)
	}

	// Clearing require removes the flag.
	osq.SetExtensions(nil, 0, nil)
	for _, a := range osq.args(nil) {
		if strings.HasPrefix(a, "--extensions_require=") {
			t.Fatalf("expected no extensions_require flag, got: %v", a)
		}
	}
}

// TestArgsKeepsValuesWithSpaces verifies that flags whose values contain a space
// reach osqueryd. Elastic Agent installs under C:\Program Files on Windows by
// default, so the data and certs paths there usually contain one.
func TestArgsKeepsValuesWithSpaces(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Program Files", "Elastic")
	data := filepath.Join(dir, "run", "osquery")
	osq, err := newOsqueryD("/var/run/foobar",
		WithBinaryPath(dir),
		WithDataPath(data),
		WithLogger(logptest.NewTestingLogger(t, "osqueryd_test")))
	require.NoError(t, err, "create osqueryd runner")

	args := osq.args(Flags{"specified_identifier": "host one"})
	for _, want := range []string{
		"--extensions_autoload=" + filepath.Join(data, osqueryAutoload),
		"--database_path=" + filepath.Join(data, osqueryDb),
		"--pidfile=" + filepath.Join(data, osqueryPid),
		"--flagfile=" + filepath.Join(data, osqueryFlagfile),
		"--tls_server_certs=" + filepath.Join(dir, defaultCertsDir, "certs.pem"),
		"--specified_identifier=host one",
	} {
		assert.Contains(t, args, want, "osqueryd args must keep flags whose values contain a space")
	}
}

func TestRunNotifiesExitBeforeLogging(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell helper")
	}
	dir := t.TempDir()
	binary := osquerydPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0750), "create helper directory")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nexit 78\n"), 0700), "write process helper")
	logging := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	core, _ := observer.New(zapcore.DebugLevel)
	logger, err := logp.ConfigureWithCoreLocal(logp.Config{}, zapcore.RegisterHooks(core, func(entry zapcore.Entry) error {
		if strings.Contains(entry.Message, "osqueryd process exited with error") {
			close(logging)
			<-release
		}
		return nil
	}))
	require.NoError(t, err, "create blocking exit logger")
	q, err := newOsqueryD(filepath.Join(dir, "rpc.sock"), WithBinaryPath(dir), WithExtensionPath(binary), WithDataPath(dir), WithLogger(logger))
	require.NoError(t, err, "create daemon runner")
	exited := make(chan error, 1)
	done := make(chan error, 1)
	go func() { done <- q.Run(t.Context(), nil, func(err error) { exited <- err }) }()
	select {
	case <-logging:
	case <-time.After(5 * time.Second):
		t.Fatal("process did not reach exit logging")
	}
	select {
	case err := <-exited:
		var exitError *exec.ExitError
		require.ErrorAs(t, err, &exitError, "notify with the process error")
		assert.Equal(t, 78, exitError.ExitCode(), "preserve process exit code")
	default:
		t.Fatal("exit callback did not run before blocked logging")
	}
	select {
	case <-done:
		t.Fatal("Run returned while exit logging was blocked")
	default:
	}
	unblock()
	select {
	case err := <-done:
		require.Error(t, err, "return the process failure after logging")
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not finish after logging was released")
>>>>>>> e044c86 (x-pack/osquerybeat/internal/osqd: pass osqueryd flags whose values contain spaces (#55033))
	}
}
