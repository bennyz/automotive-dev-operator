package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/centos-automotive-suite/automotive-dev-operator/internal/buildcontract"
)

// leaseExtendInChild runs caib workspace lease extend dev with args against
// server in a child process, since the command exits its process, and
// returns its stdout, stderr and exit code. The child is this test binary
// running test, which must call leaseExtendChild first.
func leaseExtendInChild(t *testing.T, test, server string, args ...string) (string, string, int) {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+test+"$")
	cmd.Env = append(os.Environ(), "CAIB_LEASE_EXTEND_ARGS="+string(encoded), "CAIB_RUN_TEST_SERVER="+server)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if _, exited := err.(*exec.ExitError); err != nil && !exited {
		t.Fatal(err)
	}
	return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
}

// leaseExtendChild, in the child leaseExtendInChild starts, runs the command
// and exits. Elsewhere it returns.
func leaseExtendChild() {
	encoded, ok := os.LookupEnv("CAIB_LEASE_EXTEND_ARGS")
	if !ok {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(encoded), &args); err != nil {
		panic(err)
	}
	cmd := NewWorkspaceCmd(nil)
	cmd.SetArgs(append([]string{"lease", "extend", "dev", "--server", os.Getenv("CAIB_RUN_TEST_SERVER"), "--token", "test-token"}, args...))
	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(99)
	}
	os.Exit(0)
}

func TestWorkspaceLeaseExtendSendsSecondsAndFollowsItsRun(t *testing.T) {
	leaseExtendChild()
	var id string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			var request buildcontract.WorkspaceLeaseExtendRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if r.URL.Path != "/v1/workspaces/dev/lease/extend" || request.ID == "" || request.BySeconds != 7200 {
				t.Errorf("invalid lease extend request to %s: %+v", r.URL.Path, request)
			}
			id = request.ID
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"Running"}`, id)
		case strings.HasSuffix(r.URL.Path, "/logs"):
			_, _ = io.WriteString(w, "Lease lease-1 now ends at 2026-11-23 18:00:00 UTC, in 2h30m0s\n")
		default:
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"Succeeded","exitCode":0,"logBytes":50}`, id)
		}
	}))
	defer server.Close()

	stdout, stderr, code := leaseExtendInChild(t, "TestWorkspaceLeaseExtendSendsSecondsAndFollowsItsRun", server.URL, "--by", "2h")
	if code != 0 || stdout != "Lease lease-1 now ends at 2026-11-23 18:00:00 UTC, in 2h30m0s\n" {
		t.Fatalf("CLI exit %d, stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "caib workspace exec dev --run "+id) {
		t.Errorf("stderr lacks how to reattach:\n%s", stderr)
	}
}

func TestWorkspaceLeaseExtendRejectsAnInvalidByBeforeAnyRequest(t *testing.T) {
	leaseExtendChild()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing", nil},
		{"zero", []string{"--by", "0"}},
		{"negative", []string{"--by=-1h"}},
		{"unparsable", []string{"--by", "soon"}},
		{"fractional seconds", []string{"--by", "1500ms"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := leaseExtendInChild(t, "TestWorkspaceLeaseExtendRejectsAnInvalidByBeforeAnyRequest", server.URL, tc.args...)
			if code == 0 || requests.Load() != 0 {
				t.Fatalf("CLI exit %d after %d requests, stdout=%q stderr=%q", code, requests.Load(), stdout, stderr)
			}
			if !strings.Contains(stderr, "by") {
				t.Errorf("the error does not name --by: %q", stderr)
			}
		})
	}
}
