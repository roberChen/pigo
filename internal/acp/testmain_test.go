package acp

// This file keeps the whole test binary hermetic (AGENTS.md §Testing notes):
// every test in this package runs with PIGO_HOME pointing at a throwaway
// directory, so no code path under test can read the developer's real
// ~/.pigo/sessions or create ~/.pigo in a clean HOME. It is the package-wide
// backstop for the per-test isolation startPeer installs; a test that needs a
// specific PIGO_HOME (a store on disk, a trust.json that must stay absent) still
// calls t.Setenv itself, which overrides this value for the duration of the
// test.

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "pigo-acp-test-home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "acp tests: cannot create a PIGO_HOME: %v\n", err)
		os.Exit(1)
	}
	if err := os.Setenv("PIGO_HOME", home); err != nil {
		fmt.Fprintf(os.Stderr, "acp tests: cannot set PIGO_HOME: %v\n", err)
		os.RemoveAll(home)
		os.Exit(1)
	}
	// startPeer compares PIGO_HOME against this snapshot to tell a value it
	// inherited from the environment apart from one a test chose itself, so it
	// has to track what the test binary actually runs with.
	ambientPIGOHome = home

	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
