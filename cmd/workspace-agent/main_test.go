package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test run this binary as the agent.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && slices.Contains([]string{"serve", "board", "lease"}, os.Args[1]) {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// The build API starts board and lease as processes of their own, and board
// reaches the tunnel of the agent that serves. The fake jmp fails and says how
// it was called, which shows that each command got as far as jmp.
func TestBoardAndLeaseCommandsReachJmp(t *testing.T) {
	// t.TempDir names its directory after the test, too long for a socket.
	dir, err := os.MkdirTemp("", "ado")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for name, data := range map[string]string{"jmp": "#!/bin/sh\necho \"jmp $*\" >&2\nexit 3\n", "token": "secret"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	serve := exec.CommandContext(t.Context(), os.Args[0], "serve", "--state-dir", dir, "--workdir", dir, "--workspace", dir, "--export-dir", dir,
		"--listen", "127.0.0.1:0", "--files-listen", "127.0.0.1:0", "--token-file", filepath.Join(dir, "token"), "--tls-cert", "")
	serve.Stderr = os.Stderr
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serve.Wait() })
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "tunnel.sock")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent does not listen for its runs")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"board", "command", "--state-dir", dir, "--lease", "lease-1", "--", "true"},
			"workspace-agent: the tunnel to the board exited with code 3\njmp shell --lease lease-1 -- j tcp forward-tcp --address 127.0.0.1 0\n"},
		{[]string{"lease", "extend", "--lease", "lease-1", "--by", "60"},
			"workspace-agent: extending lease lease-1: exit status 3\njmp extend lease lease-1 60 -o json\n"},
	} {
		command := exec.CommandContext(ctx, os.Args[0], test.args...)
		output, err := command.CombinedOutput()
		if err == nil || command.ProcessState.ExitCode() != 1 || !strings.HasSuffix(string(output), test.want) {
			t.Errorf("%q: %v, output:\n%s\nwant exit code 1 and:\n%s", test.args, err, output, test.want)
		}
	}
}
