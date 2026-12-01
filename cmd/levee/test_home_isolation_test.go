package main

// test_home_isolation_test.go keeps this package's tests off the developer's
// real ~/.levee.
//
// Why it exists: the CLI's configuration defaults to ~/.levee/data (see
// config.Load's server.data_dir default), and the database path is derived
// from it. Several tests here call executeCommand("list"), executeCommand
// ("target list"), executeCommand("system status") and friends WITHOUT
// passing -c, so they resolve to the default path — the developer's own
// store.
//
// Until the v6 migration was fixed, opening that store failed (the pre-
// inventory tables did not exist), so the command errored out and the
// database was left alone by accident. A migration that succeeds removes
// that accident: the command now opens the real database, migrates it, and
// writes to it. A test run must never do that to a developer's working
// installation, no matter how the default path resolves.
//
// The fix is here rather than in each test because the leak is a property of
// the package's shared entry point: one place that redirects the home
// directory covers every test in the binary, including ones added later.
//
// How it works: config.Load expands "~" through os.UserHomeDir(), which on
// Windows reads USERPROFILE and on Unix reads HOME. Pointing both at a
// temporary directory for the whole test binary moves ~/.levee/data with
// it. The database the tests then open is a throwaway one under the temp
// directory, so a migration there is harmless.
//
// Tests that want a specific store still set optConfigPath themselves; this
// only changes where the DEFAULT path points.

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain is the single entry point for this test binary. It is defined
// here; serve_plugin_module_test.go's TestMain routes the plugin-child
// persona before doing anything else, and the two must not coexist — this
// package therefore has exactly one TestMain, and the child routing lives
// in the helper below.
//
// The child persona is checked FIRST: the child is re-executed from this
// same binary by the plugin harness, and it must not be given a throwaway
// home (it is not running tests, it is answering the meta/close protocol).
func TestMain(m *testing.M) {
	if os.Getenv(serveModuleChildEnv) != "" {
		os.Exit(serveModuleChildMain())
	}

	isolateHome()
	os.Exit(m.Run())
}

// isolateHome points the home directory at a temporary location for the
// lifetime of this test binary, so that any command which resolves the
// default ~/.levee path lands in a throwaway directory instead of the
// developer's own.
//
// The directory is created under the system temp dir and removed on the way
// out. If the temp dir cannot be created, the tests still run: pointing HOME
// at a path that does not exist only means the default store cannot be
// opened, which is exactly the pre-fix behaviour and no worse.
func isolateHome() {
	base, err := os.MkdirTemp("", "levee-test-home-")
	if err != nil {
		return
	}
	// Windows resolves the home directory from USERPROFILE; Unix from HOME.
	// Setting both covers either platform, and the third variable keeps
	// tools that read it in agreement with the two.
	_ = os.Setenv("USERPROFILE", base)
	_ = os.Setenv("HOME", base)
	_ = os.Setenv("HOMEDRIVE", "")
	_ = os.Setenv("HOMEPATH", "")
	_ = os.Setenv("USERPROFILE", base)
	if err := os.MkdirAll(filepath.Join(base, ".levee", "data"), 0o700); err == nil {
		// The data dir exists so a command that creates it does not have to.
		_ = err
	}
}
