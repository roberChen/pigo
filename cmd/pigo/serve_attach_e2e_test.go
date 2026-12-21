// This file tests the P5 exit criterion of the host split with the real binary
// (spec-host-standard-interface §8 P5, §10.12 TC-LIFE-001): `pigo serve --daemon`
// + `pigo attach` end to end against a loopback OpenAI-compatible model.
//
// Nothing here is in-process. The test builds ./cmd/pigo, starts it detached,
// reaches it over the real socket with `serve status`, drives a turn through
// `attach` with piped stdin, checks the session was persisted under a private
// PIGO_HOME and can be resumed, and shuts the host down with `serve stop` — plus
// the SIGTERM path a supervisor uses. The model is an httptest server on
// 127.0.0.1, every directory is a temp dir, and the child environment carries no
// inherited PIGO_* variable, so no test touches the developer's ~/.pigo, a real
// provider or the network.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostpath"
)

// e2eModelID is the model id the CLI is told to run; the mock endpoint answers
// for any model, so it only has to be stable enough to appear in listings.
const e2eModelID = "pigo-e2e-model"

// pigoBinary builds ./cmd/pigo into a temp dir and returns the binary's path.
// It skips the test when the go tool is unavailable: the e2e criterion needs a
// real binary, and a machine without a toolchain cannot produce one.
func pigoBinary(t *testing.T) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not available: skipping the real-binary e2e test")
	}
	bin := filepath.Join(t.TempDir(), "pigo")
	if goruntime.GOOS == "windows" {
		bin += ".exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, goTool, "build", "-o", bin, "./cmd/pigo")
	cmd.Dir = moduleRoot(t)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go build ./cmd/pigo: %v\n%s", err, stderr.String())
	}
	return bin
}

// moduleRoot walks up from the test's working directory to the directory that
// holds go.mod, so `go build ./cmd/pigo` runs from the module root regardless of
// which package directory `go test` started in.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod found above the test's working directory")
		}
		dir = parent
	}
}

// e2eEnv is the environment every pigo child gets: the caller's environment
// minus any PIGO_* variable (an inherited PIGO_HOME, a daemon marker from the
// developer's shell or a parent test run must not leak in), plus a private
// PIGO_HOME.
func e2eEnv(home string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PIGO_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "PIGO_HOME="+home)
}

// e2eModel is a loopback OpenAI-compatible chat endpoint: one reply split into
// two deltas, a stop chunk and [DONE], plus the /models listing a client may
// fetch.
type e2eModel struct {
	srv *httptest.Server

	mu    sync.Mutex
	chats int
}

// newE2EModel starts the mock endpoint and answers every chat completion with
// reply.
func newE2EModel(t *testing.T, reply string) *e2eModel {
	t.Helper()
	m := &e2eModel{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"id": e2eModelID}},
			})
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		m.mu.Lock()
		m.chats++
		n := m.chats
		m.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		half := len(reply) / 2
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":%q}}]}\n\n",
			n, e2eModelID, reply[:half])
		if flusher != nil {
			flusher.Flush()
		}
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n",
			n, e2eModelID, reply[half:])
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", n, e2eModelID)
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// baseURL is the OpenAI-compatible base the CLI is pointed at.
func (m *e2eModel) baseURL() string { return m.srv.URL + "/v1" }

// chatCount reports how many chat completions reached the endpoint.
func (m *e2eModel) chatCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chats
}

// pigoResult is one pigo invocation's observable outcome.
type pigoResult struct {
	stdout string
	stderr string
	code   int
}

// runPigo runs the built binary with args in workDir, feeding stdin when it is
// non-empty. Every step is bounded: a hung host fails the step with the output it
// produced instead of hanging the package until the go test timeout.
func runPigo(t *testing.T, bin, workDir string, env []string, stdin string, timeout time.Duration, args ...string) pigoResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	code := 0
	if err != nil {
		if ctx.Err() != nil {
			t.Fatalf("pigo %v timed out after %s (stdout=%q stderr=%q)", args, timeout, out.String(), errOut.String())
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("pigo %v: %v", args, err)
		}
		code = exitErr.ExitCode()
	}
	return pigoResult{stdout: out.String(), stderr: errOut.String(), code: code}
}

// e2eSessionID pulls the id out of attach's "session <id> in <cwd>" banner.
func e2eSessionID(t *testing.T, stdout string) string {
	t.Helper()
	for _, line := range strings.Split(stdout, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "session "); ok {
			if id, _, found := strings.Cut(rest, " "); found {
				return id
			}
		}
	}
	t.Fatalf("no session id in attach output: %q", stdout)
	return ""
}

// e2eSessionFiles joins the session store's file names into one searchable blob,
// so a test can assert the session was persisted under its id.
func e2eSessionFiles(t *testing.T, home string) string {
	t.Helper()
	store := filepath.Join(home, "sessions")
	entries, err := os.ReadDir(store)
	if err != nil {
		t.Fatalf("read session store %s: %v", store, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, "\n")
}

// stopDaemonOnCleanup tears the daemon down even when an assertion failed
// mid-test. Without it a failing assertion would leak a detached process past
// the test run: it first tries the user-facing `serve stop`, then kills the pid
// the state file names when the host is still there.
func stopDaemonOnCleanup(t *testing.T, bin, dir, workDir string, env []string) {
	t.Helper()
	t.Cleanup(func() {
		st, err := hostpath.ReadState(dir)
		if err != nil || st.PID <= 0 {
			return // the test already stopped the daemon and it removed its files
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		stop := exec.CommandContext(ctx, bin, "serve", "stop", "--dir", dir)
		stop.Dir = workDir
		stop.Env = env
		_ = stop.Run()
		if _, err := hostpath.ReadState(dir); err == nil {
			// The graceful path did not finish: kill what the state file names.
			if p, err := os.FindProcess(st.PID); err == nil {
				_ = p.Kill()
			}
		}
		deadline := time.Now().Add(10 * time.Second)
		for hostpath.Probe(hostpath.SocketPath(dir), 50*time.Millisecond) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
	})
}

// serveArgs are the flags the real binary is started with: the loopback model
// and a state dir, with tools off so a turn is one chat completion.
func serveArgs(dir, baseURL string) []string {
	return []string{
		"serve", "--daemon", "--dir", dir,
		"--provider", "openai",
		"-m", e2eModelID,
		"-k", "test-key",
		"--base-url", baseURL,
		"--no-tools",
	}
}

// awaitHostFilesGone waits until none of the host's socket, state and token
// files exist. The daemon removes them at the end of its shutdown, after the
// listener closed, so polling is the only way to observe that it finished.
func awaitHostFilesGone(t *testing.T, dir string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		socket := hostpath.SocketPath(dir)
		_, sockErr := os.Stat(socket)
		_, stateErr := os.Stat(hostpath.StatePath(dir))
		_, tokenErr := os.Stat(hostpath.TokenPath(dir))
		if os.IsNotExist(sockErr) && os.IsNotExist(stateErr) && os.IsNotExist(tokenErr) &&
			!hostpath.Probe(socket, 50*time.Millisecond) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("host files in %s were not cleaned up in %s (socket stat %v, state stat %v, token stat %v, probe %v)",
				dir, timeout, sockErr, stateErr, tokenErr, hostpath.Probe(socket, 50*time.Millisecond))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestServeDaemonAttachE2E is the P5 exit criterion: the real binary starts a
// detached host on a loopback model, `serve status` sees it, `attach` runs a
// turn over the socket and detaches, the session is persisted under PIGO_HOME
// and resumes, and `serve stop` removes every file the host wrote.
func TestServeDaemonAttachE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e test builds and runs the real pigo binary")
	}
	bin := pigoBinary(t)
	const reply = "e2e reply from the mock model"
	llm := newE2EModel(t, reply)
	home := t.TempDir()
	workDir := t.TempDir()
	dir := filepath.Join(t.TempDir(), "hoststate")
	env := e2eEnv(home)
	stopDaemonOnCleanup(t, bin, dir, workDir, env)

	// 1. serve --daemon: the parent returns only once the child is listening.
	start := runPigo(t, bin, workDir, env, "", 30*time.Second, serveArgs(dir, llm.baseURL())...)
	if start.code != 0 {
		t.Fatalf("serve --daemon exit = %d\nstdout: %s\nstderr: %s", start.code, start.stdout, start.stderr)
	}
	socket := hostpath.SocketPath(dir)
	if !strings.Contains(start.stdout, "pigo host listening on "+socket) {
		t.Fatalf("serve --daemon stdout = %q, want the listening line for %s", start.stdout, socket)
	}
	state, err := hostpath.ReadState(dir)
	if err != nil {
		t.Fatalf("read state after daemon start: %v", err)
	}
	if state.PID <= 0 {
		t.Fatalf("state file names no pid: %+v", state)
	}

	// 2. serve status reaches the detached child and reports its pid, and the
	// host itself reports that it is detached (host.status daemon, §4.2).
	status := runPigo(t, bin, workDir, env, "", 20*time.Second, "serve", "status", "--dir", dir)
	if status.code != 0 {
		t.Fatalf("serve status exit = %d\nstdout: %s\nstderr: %s", status.code, status.stdout, status.stderr)
	}
	for _, want := range []string{
		fmt.Sprintf("pid %d,", state.PID),
		"socket " + socket,
		"live session(s)",
	} {
		if !strings.Contains(status.stdout, want) {
			t.Fatalf("serve status stdout = %q, want it to contain %q", status.stdout, want)
		}
	}
	c, err := hostclient.Connect(hostclient.Options{Dir: dir, Client: "e2e-status"})
	if err != nil {
		t.Fatalf("connect to the real daemon: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	st, err := c.ServerStatus(ctx)
	cancel()
	_ = c.Close()
	if err != nil {
		t.Fatalf("host.status from the real daemon: %v", err)
	}
	if !st.Daemon {
		t.Fatal("the detached host reported daemon=false in host.status")
	}
	if st.PID != state.PID {
		t.Fatalf("host.status pid = %d, want the state file's %d", st.PID, state.PID)
	}

	// 3. attach drives one turn: a new session in the host's working directory,
	// piped stdin (the prompt line, then /exit to detach).
	attached := runPigo(t, bin, workDir, env, "hello from the e2e test\n/exit\n", 45*time.Second,
		"attach", "--dir", dir)
	if attached.code != 0 {
		t.Fatalf("attach exit = %d\nstdout: %s\nstderr: %s", attached.code, attached.stdout, attached.stderr)
	}
	if !strings.Contains(attached.stdout, reply) {
		t.Fatalf("attach did not render the model reply: %q", attached.stdout)
	}
	if !strings.Contains(attached.stdout, "detached from ") {
		t.Fatalf("attach did not report the detach: %q", attached.stdout)
	}
	// The new session is rooted at the host's working directory: the daemon
	// child inherited the parent's, which is workDir (or its resolved path).
	root, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		root = workDir
	}
	if !strings.Contains(attached.stdout, " in "+workDir) && !strings.Contains(attached.stdout, " in "+root) {
		t.Fatalf("new session is not rooted at the host's working directory %s: %q", workDir, attached.stdout)
	}
	if llm.chatCount() == 0 {
		t.Fatal("the turn completed without reaching the mock model")
	}
	id := e2eSessionID(t, attached.stdout)

	// 4. The session was persisted under the private PIGO_HOME...
	if files := e2eSessionFiles(t, home); !strings.Contains(files, id) {
		t.Fatalf("session %s was not persisted under %s/sessions: %q", id, home, files)
	}
	// ...and a second attach resumes it with its history replayed.
	resumed := runPigo(t, bin, workDir, env, "/exit\n", 45*time.Second, "attach", "--dir", dir, id)
	if resumed.code != 0 {
		t.Fatalf("resume attach exit = %d\nstdout: %s\nstderr: %s", resumed.code, resumed.stdout, resumed.stderr)
	}
	for _, want := range []string{"resumed " + id, "2 messages", reply} {
		if !strings.Contains(resumed.stdout, want) {
			t.Fatalf("resume attach stdout = %q, want it to contain %q", resumed.stdout, want)
		}
	}

	// 5. serve stop shuts the daemon down and removes its files.
	stop := runPigo(t, bin, workDir, env, "", 45*time.Second, "serve", "stop", "--dir", dir)
	if stop.code != 0 {
		t.Fatalf("serve stop exit = %d\nstdout: %s\nstderr: %s", stop.code, stop.stdout, stop.stderr)
	}
	if !strings.Contains(stop.stdout, "pigo host stopped") {
		t.Fatalf("serve stop stdout = %q, want the stopped confirmation", stop.stdout)
	}
	awaitHostFilesGone(t, dir, 10*time.Second)
}

// TestServeDaemonSIGTERMShutsDownCleanly is TC-LIFE-001 at the CLI boundary: a
// detached host that receives SIGTERM (what systemd, launchd or `docker stop`
// sends) shuts down gracefully — it stops answering and removes its socket, state
// and token files — instead of dying dirty and leaving them behind. A foreground
// host would be this test's own child process; the daemon's own session is what
// makes the signal path reachable from outside.
func TestServeDaemonSIGTERMShutsDownCleanly(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e test builds and runs the real pigo binary")
	}
	if goruntime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM: a detached host there is stopped through serve stop")
	}
	bin := pigoBinary(t)
	llm := newE2EModel(t, "unused reply")
	home := t.TempDir()
	workDir := t.TempDir()
	dir := filepath.Join(t.TempDir(), "hoststate")
	env := e2eEnv(home)
	stopDaemonOnCleanup(t, bin, dir, workDir, env)

	start := runPigo(t, bin, workDir, env, "", 30*time.Second, serveArgs(dir, llm.baseURL())...)
	if start.code != 0 {
		t.Fatalf("serve --daemon exit = %d\nstdout: %s\nstderr: %s", start.code, start.stdout, start.stderr)
	}
	state, err := hostpath.ReadState(dir)
	if err != nil {
		t.Fatalf("read state after daemon start: %v", err)
	}
	if state.PID <= 0 {
		t.Fatalf("state file names no pid: %+v", state)
	}
	proc, err := os.FindProcess(state.PID)
	if err != nil {
		t.Fatalf("find daemon pid %d: %v", state.PID, err)
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM to daemon pid %d: %v", state.PID, err)
	}
	awaitHostFilesGone(t, dir, 20*time.Second)
}
