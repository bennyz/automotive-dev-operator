package workspaceagent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

func newTestTunnel() *Tunnel { return NewTunnel(slog.New(slog.DiscardHandler)) }

func ensureTunnel(t *testing.T, tunnel *Tunnel, lease string) openTunnel {
	t.Helper()
	open, err := tunnel.ensure(t.Context(), lease)
	if err != nil {
		t.Fatalf("ensure(%q): %v", lease, err)
	}
	return open
}

func TestTunnelIsKeptForItsLease(t *testing.T) {
	board := newFakeBoard(t)
	tunnel := newTestTunnel()

	first := ensureTunnel(t, tunnel, "lease-1")
	if first.port != "41001" {
		t.Errorf("port = %q, want the one jmp printed", first.port)
	}
	if again := ensureTunnel(t, tunnel, "lease-1"); again != first {
		t.Errorf("tunnel %+v replaced %+v", again, first)
	}
	board.keptTunnel()
	// The tunnel listens on a port the OS picks, for the workspace alone.
	if calls := board.jmpCalls(); !slices.Equal(calls, []string{"shell --lease lease-1 -- j tcp forward-tcp --address 127.0.0.1 0"}) {
		t.Errorf("jmp calls: %q", calls)
	}
}

// Requests that come together wait for one tunnel instead of each opening one.
func TestTunnelIsSharedByRequestsThatComeTogether(t *testing.T) {
	board := newFakeBoard(t)
	tunnel := newTestTunnel()
	errs := make(chan error, 4)
	for range cap(errs) {
		go func() {
			_, err := tunnel.ensure(t.Context(), "lease-1")
			errs <- err
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	board.keptTunnel()
}

// A workspace's lease can change while it runs, and with it the board.
func TestTunnelIsReplacedForAnotherLease(t *testing.T) {
	board := newFakeBoard(t)
	tunnel := newTestTunnel()
	ensureTunnel(t, tunnel, "lease-1")
	old := board.keptTunnel()

	second := ensureTunnel(t, tunnel, "lease-2")
	waitGone(t, old)
	if calls := board.jmpCalls(); len(calls) != 2 || !strings.Contains(calls[1], "--lease lease-2 ") {
		t.Errorf("jmp calls: %q", calls)
	}
	if again := ensureTunnel(t, tunnel, "lease-2"); again != second {
		t.Errorf("tunnel %+v replaced %+v", again, second)
	}
}

func TestTunnelIsReplacedOnceItExited(t *testing.T) {
	board := newFakeBoard(t)
	tunnel := newTestTunnel()
	first := ensureTunnel(t, tunnel, "lease-1")
	old := board.keptTunnel()
	// Only jmp itself: what it started must go with it.
	if err := syscall.Kill(old.pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGone(t, old)
	<-first.process.ended

	if second := ensureTunnel(t, tunnel, "lease-1"); second.port == first.port || second.id == first.id {
		t.Errorf("tunnel %+v is the one that exited, %+v", second, first)
	}
	if tunnels := board.tunnels(); len(tunnels) != 2 || tunnels[1].gone() {
		t.Errorf("tunnels %+v", tunnels)
	}
}

// A tunnel that does not open fails its request with what jmp said, and is not
// kept.
func TestTunnelThatDoesNotOpenSaysWhy(t *testing.T) {
	for name, test := range map[string]struct {
		jmp  string
		wait time.Duration
		want string
	}{
		"exits": {"echo 'Error: lease lease-1 has already ended' >&2; echo \"$$ $$\" >> jmp.tunnels; exit 3", time.Minute, "the tunnel to the board exited with code 3\nError: lease lease-1 has already ended"},
		"hangs": {"echo connecting >&2; echo \"$$ $$\" >> jmp.tunnels; exec sleep 60", 200 * time.Millisecond, "timed out waiting for the tunnel to the board\nconnecting"},
	} {
		t.Run(name, func(t *testing.T) {
			board := newFakeBoard(t)
			working := board.read("jmp")
			board.script("jmp", test.jmp)
			tunnel := newTestTunnel()

			var err error
			board.untilWritten("jmp.tunnels", test.wait, func(wait time.Duration) {
				tunnel.wait = wait
				_, err = tunnel.ensure(t.Context(), "lease-1")
			})
			if err == nil || err.Error() != test.want {
				t.Fatalf("err = %v, want %q", err, test.want)
			}
			for _, old := range board.tunnels() {
				waitGone(t, old)
			}
			tunnel.wait = time.Minute
			board.write("jmp", working)
			ensureTunnel(t, tunnel, "lease-1")
		})
	}
}

// A run that is cancelled takes the tunnel it was opening with it, and a run
// that waits for another's tunnel can be cancelled too.
func TestTunnelRequestsEndWhenTheirRunGoesAway(t *testing.T) {
	board := newFakeBoard(t)
	working := board.read("jmp")
	board.script("jmp", "echo \"$$ $$\" >> jmp.tunnels; exec sleep 60")
	tunnel := newTestTunnel()
	request := func() (context.CancelFunc, chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := tunnel.ensure(ctx, "lease-1")
			result <- err
		}()
		return cancel, result
	}
	cancelOpening, opening := request()
	for deadline := time.Now().Add(15 * time.Second); len(board.tunnels()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no tunnel was started")
		}
	}
	cancelWaiting, waiting := request()
	cancelWaiting()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Errorf("waiting request: %v", err)
	}
	old := board.keptTunnel()
	cancelOpening()
	if err := <-opening; !errors.Is(err, context.Canceled) {
		t.Errorf("opening request: %v", err)
	}
	waitGone(t, old)

	board.write("jmp", working)
	ensureTunnel(t, tunnel, "lease-1")
}

// A run may only drop the tunnel it used, not one that another run opened
// since.
func TestTunnelDropNamesTheTunnel(t *testing.T) {
	board := newFakeBoard(t)
	tunnel := newTestTunnel()
	first := ensureTunnel(t, tunnel, "lease-1")
	old := board.keptTunnel()
	tunnel.drop(first.id)
	waitGone(t, old)

	second := ensureTunnel(t, tunnel, "lease-1")
	tunnel.drop(first.id)
	if again := ensureTunnel(t, tunnel, "lease-1"); again != second {
		t.Errorf("dropping tunnel %d dropped tunnel %d", first.id, second.id)
	}
}

// What leaves jmp's process group can go on holding its output. The tunnel
// must end all the same: whoever stops it waits for that, and other runs wait
// for them.
func TestTunnelEndsWhileAChildHoldsItsOutput(t *testing.T) {
	board := newFakeBoard(t)
	board.script("jmp", `setsid sh -c 'echo $$ >> left.pids; exec sleep 60' &
while [ ! -e left.pids ]; do sleep 0.1; done
echo "$$ $$" >> jmp.tunnels
echo 127.0.0.1:41001
exec sleep 60`)
	tunnel := newTestTunnel()
	open := ensureTunnel(t, tunnel, "lease-1")
	started := time.Now()
	tunnel.drop(open.id)
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Errorf("drop took %v", elapsed)
	}
}

// jmp can say anything before and after the address, in pieces of any size.
func TestTunnelReadsThePortAndTheLastOutput(t *testing.T) {
	p := &tunnelProcess{port: make(chan string, 1)}
	p.read(iotest.OneByteReader(strings.NewReader("WARNING: 127.0.0.1:1 is not it\n127.0.0.1:41001\n")))
	select {
	case port := <-p.port:
		if port != "41001" {
			t.Errorf("port = %q, want 41001", port)
		}
	default:
		t.Error("no port")
	}
	last := strings.Repeat("retrying\n", 1000) + "Error: the lease has ended\n"
	p.read(strings.NewReader(last))
	if want := last[len(last)-tunnelOutputBytes:]; string(p.output) != want {
		t.Errorf("output is %d bytes that end in %q, want the last %d", len(p.output), p.output[max(0, len(p.output)-40):], len(want))
	}
}

// An agent that is killed leaves its socket behind.
func TestListenTunnelReplacesTheSocketOfAnAgentThatDied(t *testing.T) {
	_, stateDir := newBoardAgent(t)
	listener, err := ListenTunnel(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()
}
