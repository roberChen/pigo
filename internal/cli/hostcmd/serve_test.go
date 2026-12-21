// This file tests `pigo serve`'s dispatch and foreground lifecycle
// (spec-host-standard-interface §5.1, §5.5, §6.4, §7.3, §8 P5; TC-SOCK-010):
// the start/status/stop actions in serve.go against a real host on a private
// state directory, the status fallbacks (no host at all, and the footprint of a
// host that died without cleaning up), `--dir` resolution (explicit, default
// from PIGO_HOME, relative, missing), a refused second host, and the `--approve`
// pass-through to the manager that must not touch the shared trust store.
//
// The host behind every case is the scripted factory from harness_test.go, so
// nothing here needs a provider, network or credentials; the socket transport,
// the token handshake, the manager and the state directory are production code.
// Every fixture runs on a temp dir with a private PIGO_HOME, so no test reads or
// writes the developer's real ~/.pigo (AGENTS.md testing rule).
package hostcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostpath"
)

// remainingHostFiles lists the host artifacts still present in dir, so a failed
// "stop removed everything" assertion names what was left instead of just false.
func remainingHostFiles(dir string) []string {
	left := make([]string, 0, 3)
	for _, path := range []string{hostpath.SocketPath(dir), hostpath.StatePath(dir), hostpath.TokenPath(dir)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			left = append(left, path)
		}
	}
	return left
}

// TestNewFactoryResolvesThinkingLevel covers the assembly seam `pigo serve` uses:
// the CLI's string flags become a session factory, and an unusable
// --thinking-level is a hard error (a host that silently ignored it would serve
// at the wrong effort).
func TestNewFactoryResolvesThinkingLevel(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	// The layered config lookup reads ./.pigo/config.json, so keep the project
	// layer inside a temp dir: the developer's real one must not leak in.
	t.Chdir(t.TempDir())

	if _, err := NewFactory(FactoryOptions{Model: "m", ThinkingLevel: "hyper"}); err == nil {
		t.Fatal("an invalid thinking level was accepted")
	} else if !strings.Contains(err.Error(), "thinkingLevel") {
		t.Fatalf("error = %q, want it to name the bad setting", err)
	}

	// An unset level resolves from the config chain (default medium); the
	// explicit ones are carried through. Both must produce a usable factory.
	for _, level := range []string{"", "off", "high"} {
		f, err := NewFactory(FactoryOptions{
			Model:         "m",
			Provider:      "openai",
			BaseURL:       "http://127.0.0.1:1/v1",
			APIKey:        "test-key",
			ThinkingLevel: level,
			NoTools:       true,
		})
		if err != nil {
			t.Fatalf("NewFactory(thinking %q): %v", level, err)
		}
		if f == nil {
			t.Fatalf("NewFactory(thinking %q) returned a nil factory", level)
		}
	}
}

// TestServeForegroundStartStatusStop walks the three actions a foreground host
// lives through: start (listening line, socket/state/token on disk), status
// (pid, uptime, live session count, socket) and stop (graceful shutdown, all
// files removed, the serve call returns 0).
func TestServeForegroundStartStatusStop(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	factory := &fakeFactory{reply: "ok"}

	serve := serveInBackground(t, ServeOptions{Dir: dir, Build: "test", Factory: factory})
	awaitSocket(t, dir)
	// The startup line names the socket and this process: a foreground host is
	// the caller's own process.
	waitForOutput(t, serve.out, fmt.Sprintf("pigo host listening on %s (pid %d)", hostpath.SocketPath(dir), os.Getpid()))

	// One live session, so `status` reports a count that would read 0 if the
	// probe never reached the host rather than merely reaching an idle one.
	c := connectFixture(t, dir, "serve-status-test")
	created, err := c.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if created.Session.ID == "" {
		t.Fatal("session.create returned no session id")
	}

	var out, errOut bytes.Buffer
	if code := Run([]string{"status"}, ServeOptions{Dir: dir}, &out, &errOut); code != 0 {
		t.Fatalf("status exit = %d, stderr = %q", code, errOut.String())
	}
	for _, want := range []string{
		fmt.Sprintf("pid %d,", os.Getpid()),
		"up since ",
		"1 live session(s)",
		"socket " + hostpath.SocketPath(dir),
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status output = %q, want it to contain %q", out.String(), want)
		}
	}
	if errOut.Len() != 0 {
		t.Fatalf("status wrote to stderr: %q", errOut.String())
	}

	// host.status reports a foreground host as not detached (§4.2).
	st, err := c.ServerStatus(context.Background())
	if err != nil {
		t.Fatalf("host.status: %v", err)
	}
	if st.Daemon {
		t.Fatal("a foreground host reported daemon=true")
	}
	if st.PID != os.Getpid() {
		t.Fatalf("host.status pid = %d, want the foreground process's %d", st.PID, os.Getpid())
	}
	if st.Sessions != 1 {
		t.Fatalf("host.status sessions = %d, want 1", st.Sessions)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}

	// stop is the graceful path: the host finalizes, removes its files and the
	// foreground serve returns 0.
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"stop"}, ServeOptions{Dir: dir}, &out, &errOut); code != 0 {
		t.Fatalf("stop exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "pigo host stopped") {
		t.Fatalf("stop output = %q, want the stopped confirmation", out.String())
	}
	if code := serve.wait(t); code != 0 {
		t.Fatalf("foreground serve exited %d: %s", code, serve.errOut.String())
	}
	if left := remainingHostFiles(dir); len(left) != 0 {
		t.Fatalf("stop returned but the host files remain: %v", left)
	}
	if !hostFilesGone(dir) {
		t.Fatal("hostFilesGone disagrees with the state directory after stop")
	}
}

// TestServeExplicitStartActionIgnoresTrailingArgs pins two dispatch facts: the
// "start" action is spelled out explicitly (not only the empty default), and Run
// reads only the first positional argument, so a stray trailing one neither
// fails the invocation nor changes the action.
func TestServeExplicitStartActionIgnoresTrailingArgs(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()

	out, errOut := &syncBuffer{}, &syncBuffer{}
	var code int
	done := make(chan struct{})
	go func() {
		defer close(done)
		code = Run([]string{"start", "ignored-extra-arg"}, ServeOptions{
			Dir: dir, Build: "test", Factory: &fakeFactory{reply: "ok"},
		}, out, errOut)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		var o, e bytes.Buffer
		Run([]string{"stop"}, ServeOptions{Dir: dir}, &o, &e)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("serve did not exit after stop: %s", errOut.String())
		}
	})

	awaitSocket(t, dir)
	waitForOutput(t, out, "pigo host listening on")

	var statusOut, statusErr bytes.Buffer
	if got := Run([]string{"status"}, ServeOptions{Dir: dir}, &statusOut, &statusErr); got != 0 {
		t.Fatalf("status exit = %d, stderr = %q", got, statusErr.String())
	}
	var stopOut, stopErr bytes.Buffer
	if got := Run([]string{"stop"}, ServeOptions{Dir: dir}, &stopOut, &stopErr); got != 0 {
		t.Fatalf("stop exit = %d, stderr = %q", got, stopErr.String())
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not return after stop")
	}
	if code != 0 {
		t.Fatalf("explicit start action exited %d: %s", code, errOut.String())
	}
}

// TestServeStatusWithoutHost covers the "nothing is listening" answer of
// `serve status`: exit 1 and the message on stdout, for an explicit --dir, for
// the PIGO_HOME default, and with a trailing positional argument that Run
// ignores rather than rejects.
func TestServeStatusWithoutHost(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	cases := []struct {
		name string
		args []string
		dir  string
	}{
		{name: "explicit-dir", args: []string{"status"}, dir: t.TempDir()},
		{name: "default-dir-from-pigo-home", args: []string{"status"}, dir: ""},
		{name: "trailing-arg-ignored", args: []string{"status", "extra"}, dir: t.TempDir()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := Run(tc.args, ServeOptions{Dir: tc.dir}, &out, &errOut); code != 1 {
				t.Fatalf("status exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
			}
			if !strings.Contains(out.String(), "no pigo host is running") {
				t.Fatalf("status output = %q, want the no-host message", out.String())
			}
			if errOut.Len() != 0 {
				t.Fatalf("status wrote to stderr: %q", errOut.String())
			}
		})
	}
}

// TestServeStatusReportsStaleState is the crashed-host fallback: a socket nobody
// serves, the token that went with it and a state file naming a pid that is
// gone. `serve status` must say the host is not responding and point at what
// clears it, rather than claim no host ever ran.
func TestServeStatusReportsStaleState(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	// The footprint a SIGKILLed host leaves behind: a socket that accepts
	// nothing, a token, and the state file of the pid that died.
	leftoverSocket(t, dir)
	if err := hostpath.WriteToken(dir, "stale-token"); err != nil {
		t.Fatalf("write stale token: %v", err)
	}
	if err := hostpath.WriteState(dir, hostpath.State{
		PID:       4242,
		Version:   2,
		StartedAt: time.Now().UTC(),
		Socket:    hostpath.SocketPath(dir),
	}); err != nil {
		t.Fatalf("write stale state: %v", err)
	}

	var out, errOut bytes.Buffer
	if code := Run([]string{"status"}, ServeOptions{Dir: dir}, &out, &errOut); code != 1 {
		t.Fatalf("status exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	for _, want := range []string{
		"pid 4242 is not responding",
		hostpath.SocketPath(dir),
		"the next `pigo serve` reclaims it; remove " + dir,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status output = %q, want it to contain %q", out.String(), want)
		}
	}
	if errOut.Len() != 0 {
		t.Fatalf("status wrote to stderr: %q", errOut.String())
	}
}

// TestServeStopWithoutHost pins the graceful failure of `serve stop` with
// nothing to stop: exit 1, a message on stderr, and no invented success.
func TestServeStopWithoutHost(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	cases := []struct {
		name string
		args []string
		dir  string
	}{
		{name: "explicit-dir", args: []string{"stop"}, dir: t.TempDir()},
		{name: "default-dir-from-pigo-home", args: []string{"stop"}, dir: ""},
		{name: "trailing-arg-ignored", args: []string{"stop", "extra"}, dir: t.TempDir()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := Run(tc.args, ServeOptions{Dir: tc.dir}, &out, &errOut); code != 1 {
				t.Fatalf("stop exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
			}
			if !strings.Contains(errOut.String(), "pigo serve stop: no running host") {
				t.Fatalf("stderr = %q, want the no-running-host message", errOut.String())
			}
			if out.Len() != 0 {
				t.Fatalf("stop with no host wrote to stdout: %q", out.String())
			}
		})
	}
}

// TestServeUnknownAction pins the dispatch fallthrough: an unknown action is a
// usage error (exit 2) naming what was asked for and what is accepted, and it
// starts nothing.
func TestServeUnknownAction(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	for _, action := range []string{"frobnicate", "restart", "Status"} {
		t.Run(action, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := Run([]string{action}, ServeOptions{Dir: t.TempDir()}, &out, &errOut); code != 2 {
				t.Fatalf("exit = %d, want 2 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
			}
			if !strings.Contains(errOut.String(), fmt.Sprintf("unknown action %q", action)) {
				t.Fatalf("stderr = %q, want it to name %q", errOut.String(), action)
			}
			if !strings.Contains(errOut.String(), "want start, status or stop") {
				t.Fatalf("stderr = %q, want the accepted actions", errOut.String())
			}
			if out.Len() != 0 {
				t.Fatalf("unknown action wrote to stdout: %q", out.String())
			}
		})
	}
}

// TestServeStartFailsWithoutAFactory pins the one required ServeOptions field:
// the transport never assembles a provider or a tool registry itself, so a
// start with no factory is refused with a diagnostic instead of listening to
// nobody.
func TestServeStartFailsWithoutAFactory(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := Run(nil, ServeOptions{Dir: dir, Build: "test"}, &out, &errOut); code != 1 {
		t.Fatalf("serve with no factory exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "Factory is required") {
		t.Fatalf("stderr = %q, want the missing-factory diagnostic", errOut.String())
	}
	if strings.Contains(out.String(), "listening on") {
		t.Fatalf("a failed start claimed to listen: %q", out.String())
	}
	if hostpath.Probe(hostpath.SocketPath(dir), 50*time.Millisecond) {
		t.Fatal("a host listened despite having no factory")
	}
}

// TestServeStartWithoutAnyStateDir covers the guard for a machine where neither
// PIGO_HOME nor a home directory resolves the state directory: the host refuses
// with the hint rather than falling back to the working directory and scattering
// host files there.
func TestServeStartWithoutAnyStateDir(t *testing.T) {
	t.Setenv("PIGO_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	var out, errOut bytes.Buffer
	if code := Run(nil, ServeOptions{Factory: &fakeFactory{}}, &out, &errOut); code != 1 {
		t.Fatalf("serve with no resolvable state dir exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "cannot resolve the state directory (set PIGO_HOME)") {
		t.Fatalf("stderr = %q, want the state-directory hint", errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("a failed start wrote to stdout: %q", out.String())
	}
}

// TestServeSecondHostRefused is TC-SOCK-010: a second host on the same state
// directory reports the pid of the host that owns it and leaves that host's
// socket, token and state untouched — and still serving new sessions.
func TestServeSecondHostRefused(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	serveInBackground(t, ServeOptions{Dir: dir, Build: "test", Factory: &fakeFactory{reply: "original"}})
	awaitSocket(t, dir)

	token, err := hostpath.ReadToken(dir)
	if err != nil {
		t.Fatalf("read token: %v", err)
	}
	state, err := hostpath.ReadState(dir)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if state.PID != os.Getpid() {
		t.Fatalf("state pid = %d, want the foreground host's %d", state.PID, os.Getpid())
	}

	// The second start runs in this process (as it does for a user who forgets
	// one is up); bound it so a regression that let it bind fails the test
	// instead of hanging it.
	out, errOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- Run(nil, ServeOptions{Dir: dir, Build: "test", Factory: &fakeFactory{reply: "second"}}, out, errOut)
	}()
	var code int
	select {
	case code = <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("the second serve did not return; stdout=%q stderr=%q", out.String(), errOut.String())
	}
	if code != 1 {
		t.Fatalf("second serve exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), "listening on") {
		t.Fatalf("the refused second host claimed to listen: %q", out.String())
	}
	want := fmt.Sprintf("a pigo host is already running (pid %d)", os.Getpid())
	if !strings.Contains(errOut.String(), want) {
		t.Fatalf("stderr = %q, want it to contain %q", errOut.String(), want)
	}

	// State integrity: the running host still owns the socket, token and state.
	if got, err := hostpath.ReadToken(dir); err != nil || got != token {
		t.Fatalf("token = %q (%v), want the running host's token unchanged", got, err)
	}
	if got, err := hostpath.ReadState(dir); err != nil || got.PID != state.PID {
		t.Fatalf("state = %+v (%v), want the running host's pid %d", got, err, state.PID)
	}
	var statusOut, statusErr bytes.Buffer
	if c := Run([]string{"status"}, ServeOptions{Dir: dir}, &statusOut, &statusErr); c != 0 {
		t.Fatalf("status after the refused start exit = %d, stderr = %q", c, statusErr.String())
	}
	if !strings.Contains(statusOut.String(), fmt.Sprintf("pid %d,", os.Getpid())) {
		t.Fatalf("status after the refused start = %q, want the original host's pid", statusOut.String())
	}
	// The original host is still fully usable by a client.
	c := connectFixture(t, dir, "after-refused-start")
	if _, err := c.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: t.TempDir()}); err != nil {
		t.Fatalf("the refused second host disturbed the running one: create session: %v", err)
	}
}

// TestServeDirResolution covers how ServeOptions.Dir is resolved: an empty Dir
// falls back to PIGO_HOME (hostpath.DefaultDir), a missing directory is created
// on start, and a relative one is resolved against the working directory.
func TestServeDirResolution(t *testing.T) {
	t.Run("default-dir-is-pigo-home", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PIGO_HOME", home)

		serve := serveInBackground(t, ServeOptions{Dir: "", Build: "test", Factory: &fakeFactory{reply: "ok"}})
		awaitSocket(t, home)
		waitForOutput(t, serve.out, "pigo host listening on "+hostpath.SocketPath(home))
		for _, path := range []string{hostpath.SocketPath(home), hostpath.StatePath(home), hostpath.TokenPath(home)} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("state dir %s (PIGO_HOME) has no %s: %v", home, path, err)
			}
		}

		var statusOut, statusErr bytes.Buffer
		if code := Run([]string{"status"}, ServeOptions{}, &statusOut, &statusErr); code != 0 {
			t.Fatalf("status (default dir) exit = %d, stderr = %q", code, statusErr.String())
		}
		if !strings.Contains(statusOut.String(), "socket "+hostpath.SocketPath(home)) {
			t.Fatalf("status (default dir) = %q, want the PIGO_HOME socket", statusOut.String())
		}
		var stopOut, stopErr bytes.Buffer
		if code := Run([]string{"stop"}, ServeOptions{}, &stopOut, &stopErr); code != 0 {
			t.Fatalf("stop (default dir) exit = %d, stderr = %q", code, stopErr.String())
		}
		if code := serve.wait(t); code != 0 {
			t.Fatalf("serve exited %d: %s", code, serve.errOut.String())
		}
		if left := remainingHostFiles(home); len(left) != 0 {
			t.Fatalf("stop (default dir) left host files behind: %v", left)
		}
	})

	t.Run("missing-dir-is-created", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := filepath.Join(t.TempDir(), "nested", "state")
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("precondition: %s should not exist (stat error %v)", dir, err)
		}

		serve := serveInBackground(t, ServeOptions{Dir: dir, Build: "test", Factory: &fakeFactory{reply: "ok"}})
		awaitSocket(t, dir)
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("serve did not create the state dir: %v", err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}

		var stopOut, stopErr bytes.Buffer
		if code := Run([]string{"stop"}, ServeOptions{Dir: dir}, &stopOut, &stopErr); code != 0 {
			t.Fatalf("stop exit = %d, stderr = %q", code, stopErr.String())
		}
		if code := serve.wait(t); code != 0 {
			t.Fatalf("serve exited %d: %s", code, serve.errOut.String())
		}
	})

	t.Run("relative-dir-resolves-against-cwd", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		root := t.TempDir()
		// Not parallel: t.Chdir moves the whole process, and the background host
		// resolves its relative state directory against it.
		t.Chdir(root)
		const rel = "relstate"

		serve := serveInBackground(t, ServeOptions{Dir: rel, Build: "test", Factory: &fakeFactory{reply: "ok"}})
		awaitSocket(t, rel)
		waitForOutput(t, serve.out, "pigo host listening on "+filepath.Join(rel, "server.sock"))

		// Everything lands under the working directory, not beside the binary or
		// in the home directory.
		if _, err := os.Stat(filepath.Join(root, rel, "server.sock")); err != nil {
			t.Fatalf("relative --dir did not resolve against the working directory: %v", err)
		}

		var statusOut, statusErr bytes.Buffer
		if code := Run([]string{"status"}, ServeOptions{Dir: rel}, &statusOut, &statusErr); code != 0 {
			t.Fatalf("status exit = %d, stderr = %q", code, statusErr.String())
		}
		if !strings.Contains(statusOut.String(), "socket "+filepath.Join(rel, "server.sock")) {
			t.Fatalf("status = %q, want the relative socket path", statusOut.String())
		}
		var stopOut, stopErr bytes.Buffer
		if code := Run([]string{"stop"}, ServeOptions{Dir: rel}, &stopOut, &stopErr); code != 0 {
			t.Fatalf("stop exit = %d, stderr = %q", code, stopErr.String())
		}
		if code := serve.wait(t); code != 0 {
			t.Fatalf("serve exited %d: %s", code, serve.errOut.String())
		}
		if left := remainingHostFiles(rel); len(left) != 0 {
			t.Fatalf("stop left host files behind: %v", left)
		}
	})
}

// TestServeApproveReachesFactoryWithoutPersistingTrust is the P5 --approve
// contract: --approve is handed to the manager as Config.Approve, which reaches
// the factory's SessionConfig, and it is never written into the shared trust
// store (P5 removed the SetSessionTrust call serve.go used to make: a serve must
// not grant persistent trust, and the manager clears the per-session grant when
// the owner changes, §6.2).
func TestServeApproveReachesFactoryWithoutPersistingTrust(t *testing.T) {
	for _, approve := range []bool{true, false} {
		name := "approve-off"
		if approve {
			name = "approve-on"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			dir := t.TempDir()
			factory := &fakeFactory{reply: "ok"}
			serve := serveInBackground(t, ServeOptions{
				Dir: dir, Approve: approve, Build: "test", Factory: factory,
			})
			awaitSocket(t, dir)

			c := connectFixture(t, dir, "approve-test")
			cwd := t.TempDir()
			if _, err := c.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: cwd}); err != nil {
				t.Fatalf("create session: %v", err)
			}

			cfgs := factory.configs()
			if len(cfgs) != 1 {
				t.Fatalf("the factory built %d session(s), want 1", len(cfgs))
			}
			if cfgs[0].Approve != approve {
				t.Fatalf("SessionConfig.Approve = %v, want %v: --approve must travel to the manager, not the trust store", cfgs[0].Approve, approve)
			}
			if cfgs[0].Cwd != cwd {
				t.Fatalf("SessionConfig.Cwd = %q, want the session's %q", cfgs[0].Cwd, cwd)
			}
			if data, exists := readTrustStore(t); exists {
				t.Fatalf("serve wrote the shared trust store (trust.json = %q); --approve is per-session only", data)
			}

			var out, errOut bytes.Buffer
			if code := Run([]string{"stop"}, ServeOptions{Dir: dir}, &out, &errOut); code != 0 {
				t.Fatalf("stop exit = %d, stderr = %q", code, errOut.String())
			}
			if code := serve.wait(t); code != 0 {
				t.Fatalf("serve exited %d: %s", code, serve.errOut.String())
			}
		})
	}
}
