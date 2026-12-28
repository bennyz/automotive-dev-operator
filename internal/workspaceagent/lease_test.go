package workspaceagent

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/centos-automotive-suite/automotive-dev-operator/internal/buildcontract"
)

// fakeLease is a lease as the fake jmp knows it.
type fakeLease struct {
	lasts time.Duration
	// asked is when a scheduled lease was asked to begin, and begun when the
	// lease got its board. Neither is set for a lease that waits for one.
	asked, begun time.Time
}

// setLease makes the lease that the fake jmp prints, in the JSON of jmp 0.10.
func (b fakeBoard) setLease(lease fakeLease) {
	at := func(t time.Time) string {
		if t.IsZero() {
			return "null"
		}
		return t.In(time.FixedZone("", 2*60*60)).Format(`"2006-01-02T15:04:05.999999Z07:00"`)
	}
	b.write("lease.json", fmt.Sprintf(`{
    "namespace": "lab",
    "name": "lease-1",
    "selector": "<none>",
    "exporter_name": "board-12",
    "tags": {},
    "context": {},
    "duration": %.1f,
    "effective_duration": 438.970442,
    "begin_time": %s,
    "client": "dev",
    "exporter": "board-12",
    "conditions": [],
    "effective_begin_time": %s,
    "effective_end_time": null,
    "deprecated_labels": {},
    "shared_with": [],
    "effective_shared_with": [],
    "status": "In-Use"
}
`, lease.lasts.Seconds(), at(lease.asked), at(lease.begun)))
}

// leaseCalls returns how often the fake jmp was asked for the lease.
func (b fakeBoard) leaseCalls() int {
	b.t.Helper()
	return len(slices.DeleteFunc(b.jmpCalls(), func(call string) bool { return call != "get leases lease-1 -o json" }))
}

// extendRun runs an extend of lease-1 by two hours.
func extendRun(t *testing.T) (Run, string) {
	t.Helper()
	a := newTestAgent(t)
	create(t, a, "extend-1", strings.Replace(LeaseExtend("lease-1", 7200), Binary, os.Args[0], 1), testOptions())
	run := waitFinished(t, a, "extend-1")
	return run, readAll(t, a, "extend-1")
}

// jmp answers an extend with the lease as it is after it.
func TestLeaseExtendSaysWhenTheLeaseNowEnds(t *testing.T) {
	// Half a minute from the next minute, so a slow test does not change it.
	begun := time.Now().Add(-time.Hour - 30*time.Second)
	at := func(end time.Time) string { return end.UTC().Format("2006-01-02 15:04:05 UTC") }
	for name, test := range map[string]struct {
		lease fakeLease
		want  string
	}{
		"running": {fakeLease{lasts: 5 * time.Hour, begun: begun}, "Lease lease-1 now ends at " + at(begun.Add(5*time.Hour)) + ", in 3h59m"},
		// It ends that long after it was asked to begin, even if its board
		// was late.
		"scheduled": {fakeLease{lasts: 5 * time.Hour, asked: begun, begun: begun.Add(10 * time.Minute)},
			"Lease lease-1 now ends at " + at(begun.Add(5*time.Hour)) + ", in 3h59m"},
		"waiting for a board": {fakeLease{lasts: 150 * time.Minute}, "Lease lease-1 waits for a board and now lasts 2h30m0s once it has one\n"},
	} {
		t.Run(name, func(t *testing.T) {
			board := newFakeBoard(t)
			board.setLease(test.lease)
			run, output := extendRun(t)
			if run.Status != statusSucceeded || !strings.HasPrefix(output, test.want) || strings.Count(output, "\n") != 1 {
				t.Errorf("run = %+v, output:\n%s\nwant:\n%s", run, output, test.want)
			}
			if calls := board.jmpCalls(); !slices.Equal(calls, []string{"extend lease lease-1 7200 -o json"}) {
				t.Errorf("jmp calls: %q", calls)
			}
		})
	}
}

// What jmp started can outlive it. The answer is what jmp had printed when it
// exited: an extend that worked and fails here would be made twice.
func TestLeaseExtendTakesTheAnswerOfAJmpThatExited(t *testing.T) {
	for name, child := range map[string]string{
		"child holds its output":     leaveChild,
		"child writes to its output": lateChild,
	} {
		t.Run(name, func(t *testing.T) {
			board := newFakeBoard(t)
			board.script("lease", child+"cat lease.json")
			run, output := extendRun(t)
			if run.Status != statusSucceeded || !strings.HasPrefix(output, "Lease lease-1 now ends at ") || strings.Count(output, "\n") != 1 {
				t.Errorf("run = %+v, output:\n%s", run, output)
			}
		})
	}
}

// Jumpstarter refuses to change a lease that has ended or does not exist.
func TestLeaseExtendFailsWithWhatJmpSays(t *testing.T) {
	for name, test := range map[string]struct{ jmp, want string }{
		"ended":          {"echo 'Error: cannot modify time fields: lease has already ended' >&2; exit 1", "exit status 1\nError: cannot modify time fields: lease has already ended\n"},
		"leaves a child": {leaveChild + "echo 'Error: lease has already ended' >&2; exit 1", "exit status 1\nError: lease has already ended\n"},
		"not JSON":       {"echo extended", "unexpected answer from jmp: "},
		"not a lease":    {"echo '{}'", "unexpected answer from jmp: "},
		"no such times":  {`echo '{"duration": 60, "effective_begin_time": "soon"}'`, "unexpected answer from jmp: "},
	} {
		t.Run(name, func(t *testing.T) {
			newFakeBoard(t).script("lease", test.jmp)
			run, output := extendRun(t)
			if run.ExitCode == nil || *run.ExitCode != 1 || !strings.HasPrefix(output, "workspace-agent: extending lease lease-1: "+test.want) {
				t.Errorf("run = %+v, output:\n%s\nwant:\n%s", run, output, test.want)
			}
		})
	}
}

// jmp can hang, for example when its token has expired, and a child of its can
// hold its output after it is killed.
func TestLeaseQuestionsEndWhenJmpDoesNotAnswer(t *testing.T) {
	board := newFakeBoard(t)
	board.script("lease", "echo 'Token expired' >&2; "+leaveChild+"wait")
	started := time.Now()
	var err error
	var want string
	board.untilWritten("left.pids", 200*time.Millisecond, func(wait time.Duration) {
		_, err = askJmp(t.Context(), wait, "get", "leases", "lease-1")
		want = fmt.Sprintf("no answer from jmp within %s\nToken expired", wait)
	})
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Errorf("askJmp took %v", elapsed)
	}
}

func TestLeaseRefusesArgumentsTheBuildAPIDoesNotSend(t *testing.T) {
	board := newFakeBoard(t)
	for _, args := range [][]string{
		nil,
		{"release", "--lease", "lease-1", "--by", "60"},
		{"extend", "--lease", "lease-1"},
		{"extend", "--by", "60"},
		{"extend", "--lease", "lease-1", "--by", "0"},
		{"extend", "--lease", "lease-1", "--by", "-60"},
		{"extend", "--lease", "lease-1", "--by", "1h"},
		{"extend", "--lease", "lease-1", "--by", "60", "extra"},
	} {
		if err := Lease(args); err == nil {
			t.Errorf("Lease(%q) did not fail", args)
		}
	}
	if calls := board.read("jmp.calls"); calls != "" {
		t.Errorf("jmp calls:\n%s", calls)
	}
}

// deployOnce deploys one artifact and returns what the deploy says before the
// rsync. The deploy must succeed.
func deployOnce(t *testing.T, a *Agent, stateDir, id string) string {
	t.Helper()
	run, output := boardRun(t, a, stateDir, id, BoardDeploy("dev", "lease-1", []buildcontract.ArtifactMapping{{Src: "/a", Dest: "/a"}}))
	said, _, deployed := strings.Cut(output, "+ 'rsync'")
	if run.Status != statusSucceeded || !deployed || !strings.HasSuffix(output, "Deploy complete: 1 artifact(s)\n") {
		t.Fatalf("run = %+v, output:\n%s", run, output)
	}
	return said
}

// Asking jmp takes longer than a small deploy, so a deploy only does when the
// lease may end soon for all it knows.
func TestBoardDeployWarnsWhenTheLeaseEndsSoon(t *testing.T) {
	board := newFakeBoard(t)
	a, stateDir := newBoardAgent(t)
	begun := time.Now().Add(-2*time.Hour + 30*time.Second)
	soon := fakeLease{lasts: 2*time.Hour + 14*time.Minute, begun: begun}
	warning := "Warning: lease lease-1 ends at " + begun.Add(soon.lasts).UTC().Format("2006-01-02 15:04:05 UTC") + ", in 14m"
	for i, step := range []struct {
		name  string
		lease fakeLease
		warns bool
		asked int
	}{
		{"soon", soon, true, 1},
		{"still soon", soon, true, 2},
		{"extended", fakeLease{lasts: 2*time.Hour + 17*time.Minute, begun: begun}, false, 3},
		{"known to end later", fakeLease{lasts: 2*time.Hour + 17*time.Minute, begun: begun}, false, 3},
	} {
		board.setLease(step.lease)
		said := deployOnce(t, a, stateDir, fmt.Sprintf("deploy-%d", i))
		if step.warns {
			if !strings.HasPrefix(said, warning) || !strings.HasSuffix(said, "; to extend it: caib workspace lease extend dev --by 1h\n") || strings.Count(said, "\n") != 1 {
				t.Errorf("%s: deploy says %q, want %q", step.name, said, warning)
			}
		} else if said != "" {
			t.Errorf("%s: deploy says %q, want nothing", step.name, said)
		}
		if asked := board.leaseCalls(); asked != step.asked {
			t.Errorf("%s: jmp was asked for the lease %d times by now, want %d", step.name, asked, step.asked)
		}
	}
	board.keptTunnel()
}

// The warning only advises. The deploy says in one line that it is missing.
func TestBoardDeployGoesOnWhenJmpCannotReadTheLease(t *testing.T) {
	board := newFakeBoard(t)
	board.script("lease", "echo 'WARNING retrying' >&2; echo 'Error: service unavailable' >&2; exit 1")
	a, stateDir := newBoardAgent(t)
	want := "Could not check when the lease ends: exit status 1; WARNING retrying; Error: service unavailable\n"
	if said := deployOnce(t, a, stateDir, "deploy-1"); said != want {
		t.Errorf("deploy says %q, want %q", said, want)
	}
}

// What a run learned of the lease goes with the tunnel through it.
func TestTunnelKeepsWhenItsLeaseEnds(t *testing.T) {
	newFakeBoard(t)
	tunnel := newTestTunnel()
	ends := time.Now().Add(time.Hour)
	first := ensureTunnel(t, tunnel, "lease-1")
	if !first.leaseEnds.IsZero() {
		t.Errorf("a new tunnel's lease ends at %v", first.leaseEnds)
	}
	tunnel.setLeaseEnds(first.id, ends)
	if again := ensureTunnel(t, tunnel, "lease-1"); again.id != first.id || !again.leaseEnds.Equal(ends) {
		t.Errorf("tunnel = %+v, want %d with a lease that ends at %v", again, first.id, ends)
	}
	other := ensureTunnel(t, tunnel, "lease-2")
	tunnel.setLeaseEnds(first.id, ends)
	if again := ensureTunnel(t, tunnel, "lease-2"); again != other || !again.leaseEnds.IsZero() {
		t.Errorf("tunnel = %+v, want %+v without the other lease's end", again, other)
	}
}
