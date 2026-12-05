package main

// nested_launch_dismiss_process_test.go — real-process acceptance for #550:
// a session started with `gmux -- cmd` from inside a gmux shell must outlive
// the shell being closed in the UI.
//
// Everything below is the production stack: the real gmuxd binary, the real
// gmux CLI launching runners, a real PTY per session, and the CLI's own
// nested-launch path (GMUX=1 inside the parent's PTY re-execs a setsid'd
// runner that inherits GMUX_SESSION_ID). "Closing" a session in the web UI
// is POST /v1/sessions/{id}/dismiss, which stops the session with SIGHUP to
// its process group and a PTY hangup, so the HUP semantics are real too.
//
// The family positive control keeps the fix honest: a process launched from
// a semantic agent IS a visible family child, and dismissing the agent still
// stops and hides it.

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gmuxapp/gmux/services/gmuxd/internal/unixipc"
)

func TestNestedLaunchOutlivesDismissedShell(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the real gmuxd and gmux binaries")
	}
	if runtime.GOOS != "linux" {
		t.Skip("process sweep reads /proc")
	}
	bins := buildNestedLaunchBinaries(t)
	e := newNestedLaunchEnv(t)
	d := startDaemon(t, bins.gmuxd, e)
	t.Cleanup(func() { cleanupNestedLaunchEnv(t, d, e) })

	// The launching sessions run scripts that perform the nested launch from
	// inside their own PTY, exactly as a user typing `gmux -- cmd` would.
	stubBin := filepath.Join(e.root, "stub-bin")
	if err := os.MkdirAll(stubBin, 0o700); err != nil {
		t.Fatal(err)
	}
	nested := func(marker string) string {
		return "#!/bin/sh\n\"$GMUX_TEST_BIN\" -- sleep " + marker + "\nexec sleep 600\n"
	}
	shellScript := filepath.Join(e.root, "shell.sh")
	writeExecutable(t, shellScript, nested("601"))
	// Basename `claude` is all adapter resolution needs; the daemon then
	// classifies the session as a semantic agent.
	writeExecutable(t, filepath.Join(stubBin, "claude"), nested("602"))

	env := append(e.vars(),
		"GMUX_TEST_BIN="+bins.gmux,
		"PATH="+stubBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GOMAXPROCS=2",
	)
	launch := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bins.gmux, append([]string{"-d", "--"}, args...)...)
		cmd.Dir = e.home
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("gmux -d -- %v: %v\n%s", args, err, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}

	shellID := launch("/bin/sh", shellScript)
	agentID := launch("claude")

	shellChild := waitForNestedChild(t, e, shellID, "601")
	agentChild := waitForNestedChild(t, e, agentID, "602")
	if s := session(t, e, shellID); s["adapter"] != "shell" || s["semantic_agent"] == true {
		t.Fatalf("launching shell must be a non-agent session: %#v", s)
	}
	if s := session(t, e, agentID); s["semantic_agent"] != true {
		t.Fatalf("stub claude must be a semantic agent: %#v", s)
	}
	shellChildPID := sessionPID(t, shellChild)
	agentChildPID := sessionPID(t, agentChild)

	// Close the shell the way the web UI's close button does.
	dismiss(t, e, shellID)
	if _, visible := findSession(t, e, shellID); visible {
		t.Fatal("dismissed shell is still listed")
	}
	// The dismiss request stops its subtree synchronously before answering;
	// the grace only gives a wrongly stopped runner time to be reported.
	time.Sleep(500 * time.Millisecond)
	child, visible := findSession(t, e, shellChild["id"].(string))
	if !visible || child["alive"] != true {
		t.Fatalf("session launched from the shell did not survive closing it: visible=%v row=%#v", visible, child)
	}
	if !processAlive(shellChildPID) {
		t.Fatalf("process of the session launched from the shell (pid %d) was killed", shellChildPID)
	}
	if !processAlive(sessionPID(t, session(t, e, agentID))) {
		t.Fatal("closing the shell touched an unrelated agent")
	}

	// Positive control: an agent's children are its visible family, and
	// closing the agent still stops and hides them.
	dismiss(t, e, agentID)
	if _, visible := findSession(t, e, agentChild["id"].(string)); visible {
		t.Fatal("family child of a dismissed agent is still listed")
	}
	waitFor(t, "agent family child stopped", func() bool { return !processAlive(agentChildPID) })
}

type nestedLaunchBinaries struct{ gmux, gmuxd string }

func buildNestedLaunchBinaries(t *testing.T) nestedLaunchBinaries {
	t.Helper()
	dir := t.TempDir()
	b := nestedLaunchBinaries{gmux: filepath.Join(dir, "gmux"), gmuxd: filepath.Join(dir, "gmuxd")}
	// gmuxd locates its runner binary beside itself, so both share dir.
	for _, build := range [][]string{
		{"build", "-o", b.gmuxd, "."},
		{"build", "-o", b.gmux, "github.com/gmuxapp/gmux/cli/gmux/cmd/gmux"},
	} {
		cmd := exec.Command("go", build...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(build, " "), err, out)
		}
	}
	return b
}

// newNestedLaunchEnv mirrors newProdEnv outside the container: a short root
// (unix socket paths are length-limited), isolated HOME/XDG dirs, a private
// runner socket dir, and no devcontainer or tailscale discovery.
func newNestedLaunchEnv(t *testing.T) *prodEnv {
	t.Helper()
	root, err := os.MkdirTemp("", "gmux-nl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	e := &prodEnv{root: root, state: filepath.Join(root, "state"), run: filepath.Join(root, "run"), config: filepath.Join(root, "config"), home: filepath.Join(root, "home"), port: freePort(t)}
	for _, d := range []string{e.state, e.run, filepath.Join(e.config, "gmux"), e.home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	text := fmt.Sprintf("port = %d\n[discovery]\ndevcontainers = false\n[tailscale]\nenabled = false\n", e.port)
	if err := os.WriteFile(filepath.Join(e.config, "gmux", "host.toml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return e
}

// cleanupNestedLaunchEnv leaves nothing running. Runners are not gmuxd's
// children, so after stopping the daemon it sweeps every process carrying
// this run's private GMUX_SOCKET_DIR (runners and their PTY children).
func cleanupNestedLaunchEnv(t *testing.T, d *daemonProc, e *prodEnv) {
	t.Helper()
	d.kill()
	marker := []byte("GMUX_SOCKET_DIR=" + e.run + "\x00")
	for attempt := 0; attempt < 3; attempt++ {
		entries, _ := os.ReadDir("/proc")
		found := false
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid == os.Getpid() {
				continue
			}
			environ, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
			if err != nil || !bytes.Contains(environ, marker) {
				continue
			}
			found = true
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if !found {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// waitForNestedChild returns the live session whose command is `sleep
// marker` once it has registered with parentID as its launch parent.
func waitForNestedChild(t *testing.T, e *prodEnv, parentID, marker string) map[string]any {
	t.Helper()
	var child map[string]any
	waitFor(t, "nested child of "+parentID, func() bool {
		for _, s := range sessions(t, e) {
			cmd, _ := s["command"].([]any)
			if len(cmd) == 2 && cmd[0] == "sleep" && cmd[1] == marker && s["alive"] == true {
				if s["parent_session_id"] != parentID {
					t.Fatalf("nested launch from %s recorded parent %v", parentID, s["parent_session_id"])
				}
				child = s
				return true
			}
		}
		return false
	})
	return child
}

func findSession(t *testing.T, e *prodEnv, id string) (map[string]any, bool) {
	t.Helper()
	for _, s := range sessions(t, e) {
		if s["id"] == id {
			return s, true
		}
	}
	return nil, false
}

func sessionPID(t *testing.T, s map[string]any) int {
	t.Helper()
	pid, _ := s["pid"].(float64)
	if pid <= 0 {
		t.Fatalf("session has no pid: %#v", s)
	}
	return int(pid)
}

// processAlive reports whether pid names a running (non-zombie) process. A
// stopped session's child is reparented and may linger as a zombie when the
// test runs under a PID 1 that does not reap.
func processAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	// Field 3 follows the parenthesised comm, which may itself contain spaces.
	if i := bytes.LastIndexByte(stat, ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] != 'Z'
	}
	return true
}

func dismiss(t *testing.T, e *prodEnv, id string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://localhost/v1/sessions/"+id+"/dismiss", nil)
	resp, err := unixipc.Client(e.socket()).Do(req)
	if err != nil {
		t.Fatalf("dismiss %s: %v", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var body bytes.Buffer
		_, _ = body.ReadFrom(resp.Body)
		t.Fatalf("dismiss %s: HTTP %d %s", id, resp.StatusCode, body.String())
	}
}
