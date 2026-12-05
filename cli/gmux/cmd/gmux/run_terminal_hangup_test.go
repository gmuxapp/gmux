package main

// run_terminal_hangup_test.go — the plain-terminal half of #550: a
// foreground `gmux -- cmd` typed into an ordinary terminal must outlive that
// terminal being closed.
//
// The terminal is real: a PTY whose session leader is an interactive shell,
// with the real gmux binary started from it as the shell's foreground job.
// Closing the PTY master is what a terminal emulator does when its window
// closes; the kernel hangs the terminal up, the shell dies of SIGHUP, and the
// foreground job receives SIGHUP and EIO on its terminal reads. Nothing about
// that sequence is simulated.
//
// Mutation: drop syscall.SIGHUP from the interactive signal.Notify in
// runSession. The runner then dies of the hangup and this test fails.

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestForegroundLaunchSurvivesTerminalClose(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the real gmux binary")
	}
	bin := buildGmuxBinary(t)
	stateHome := t.TempDir()
	socketDir := filepath.Join(t.TempDir(), "sessions")
	daemon := startFakeDaemon(t, filepath.Join(stateHome, "gmux", "gmuxd.sock"))
	marker := "GMUX_SOCKET_DIR=" + socketDir
	t.Cleanup(func() { killProcessesWithEnv(marker) })

	shell := exec.Command("/bin/sh", "-i")
	shell.Env = append(launchEnv(stateHome, socketDir), "PS1=$ ", "ENV=")
	ptmx, err := pty.Start(shell) // new session, PTY as controlling terminal
	if err != nil {
		t.Fatalf("start shell on a pty: %v", err)
	}
	shellDone := make(chan struct{})
	go func() { _ = shell.Wait(); close(shellDone) }()
	// No concurrent reader: a pending Read would keep the master open past
	// Close. The few bytes of prompt and echo fit in the PTY buffer.

	if _, err := ptmx.Write([]byte(bin + " -- sleep 600\n")); err != nil {
		t.Fatalf("type the command: %v", err)
	}
	var runner, child int
	waitUntil(t, "foreground session registered and running", func() bool {
		if daemon.registered.Load() != 1 {
			return false
		}
		runner, child = findProcess(marker, bin), findProcess(marker, "sleep")
		return runner != 0 && child != 0
	})

	// Close the terminal window.
	_ = ptmx.Close()
	select {
	case <-shellDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shell outlived its terminal; the hangup did not happen")
	}
	// Give a runner killed by the hangup time to be reaped and observed.
	time.Sleep(time.Second)

	if !liveProcess(runner) {
		t.Fatalf("runner (pid %d) died when its terminal closed", runner)
	}
	if !liveProcess(child) {
		t.Fatalf("session child (pid %d) died when the terminal closed", child)
	}
	if got := daemon.deregistered.Load(); got != 0 {
		t.Fatalf("session deregistered on terminal close (%d deregistrations)", got)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// processesWithEnv lists processes whose environment contains entry, with
// their argv. The private socket dir marks exactly this test's processes.
func processesWithEnv(entry string) map[int][]string {
	out := map[int][]string{}
	entries, _ := os.ReadDir("/proc")
	needle := []byte(entry + "\x00")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		environ, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil || !bytes.Contains(environ, needle) {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		out[pid] = strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	}
	return out
}

func findProcess(envEntry, argv0 string) int {
	for pid, argv := range processesWithEnv(envEntry) {
		if len(argv) > 0 && argv[0] == argv0 && liveProcess(pid) {
			return pid
		}
	}
	return 0
}

// liveProcess reports whether pid is running and not a zombie.
func liveProcess(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	if i := bytes.LastIndexByte(stat, ')'); i >= 0 && i+2 < len(stat) {
		return stat[i+2] != 'Z'
	}
	return true
}

func killProcessesWithEnv(entry string) {
	for range 3 {
		procs := processesWithEnv(entry)
		if len(procs) == 0 {
			return
		}
		for pid := range procs {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
