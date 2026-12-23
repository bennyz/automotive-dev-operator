package testcmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/centos-automotive-suite/automotive-dev-operator/api/v1alpha1"
	"github.com/centos-automotive-suite/automotive-dev-operator/cmd/caib/commandopts"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/buildcontract"
)

// watchHandler returns a handler that polls fast.
func watchHandler(t *testing.T, serve http.HandlerFunc) *Handler {
	t.Helper()
	t.Setenv("CAIB_TOKEN", "token")
	server := httptest.NewServer(serve)
	t.Cleanup(server.Close)
	h := NewHandler(Options{Connection: &commandopts.Connection{ServerURL: server.URL}})
	h.pollInterval, h.giveUpAfter = time.Millisecond, 50*time.Millisecond
	return h
}

func writeRun(w io.Writer, phase api.TestRunPhase) {
	_ = json.NewEncoder(w).Encode(buildcontract.TestRun{Name: "demo", Phase: phase, TaskRunName: "testrun-1"})
}

// A stream that ends without the server's end marker was cut off, by a proxy or
// by the server's time limit.
func TestWatchResumesLogsUntilTheyAreComplete(t *testing.T) {
	var polls atomic.Int32
	streams := make(chan string, 10)
	h := watchHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/logs") {
			// The run goes on for a few polls after its logs are complete.
			phase := api.TestRunRunning
			if polls.Add(1) > 6 {
				phase = api.TestRunPassed
			}
			writeRun(w, phase)
			return
		}
		streams <- r.URL.Query().Get("since")
		switch len(streams) {
		case 1:
			_, _ = io.WriteString(w, "one\n")
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = io.WriteString(w, "two\n"+buildcontract.LogStreamCompleted+"\n")
		}
	})
	output := captureStdout(t, func() {
		if run, err := h.watch(t.Context(), "demo", true); err != nil || run.Phase != api.TestRunPassed {
			t.Errorf("run %+v, err %v", run, err)
		}
	})
	close(streams)
	var since []string
	for value := range streams {
		since = append(since, value)
	}
	if len(since) != 3 || since[0] != "" || since[1] == "" || since[2] == "" {
		t.Errorf("streams started at %q, want the beginning and then twice where the first one stopped", since)
	}
	if strings.Count(output, "one\n") != 1 || strings.Count(output, "two\n") != 1 {
		t.Errorf("logs:\n%s", output)
	}
}

func TestWatchReadsLogsOfFinishedRun(t *testing.T) {
	h := watchHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/logs") {
			_, _ = io.WriteString(w, "suite output\n")
			return
		}
		writeRun(w, api.TestRunFailed)
	})
	output := captureStdout(t, func() {
		if _, err := h.watch(t.Context(), "demo", true); err != nil {
			t.Error(err)
		}
	})
	if strings.Count(output, "suite output") != 1 {
		t.Errorf("logs:\n%s", output)
	}
}

func TestWatchToleratesOutages(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int // of each poll; the last one repeats
		want     int32 // polls, 0 for any number above 2
		fails    bool
	}{
		{name: "short outage", statuses: []int{200, 502, 503, 200, 0}, want: 5},
		{name: "outage without end", statuses: []int{200, 502}, fails: true},
		{name: "deleted run", statuses: []int{200, 404}, want: 2, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var polls atomic.Int32
			h := watchHandler(t, func(w http.ResponseWriter, _ *http.Request) {
				switch status := tc.statuses[min(int(polls.Add(1)), len(tc.statuses))-1]; status {
				case 0:
					writeRun(w, api.TestRunPassed)
				case http.StatusOK:
					writeRun(w, api.TestRunRunning)
				default:
					http.Error(w, "{}", status)
				}
			})
			_, err := h.watch(t.Context(), "demo", false)
			if (err != nil) != tc.fails {
				t.Errorf("err %v", err)
			}
			if got := polls.Load(); tc.want != 0 && got != tc.want || got <= 1 {
				t.Errorf("%d polls, want %d", got, tc.want)
			}
		})
	}
}

// A long log stream passes without polls. The first failed poll after it must
// not look like the end of a long outage.
func TestWatchCountsOutagesFromTheirStart(t *testing.T) {
	var polls atomic.Int32
	h := watchHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/logs") {
			time.Sleep(100 * time.Millisecond)
			_, _ = fmt.Fprintln(w, buildcontract.LogStreamCompleted)
			return
		}
		switch polls.Add(1) {
		case 1:
			writeRun(w, api.TestRunRunning)
		case 2:
			http.Error(w, "{}", http.StatusBadGateway)
		default:
			writeRun(w, api.TestRunPassed)
		}
	})
	captureStdout(t, func() {
		if _, err := h.watch(t.Context(), "demo", true); err != nil {
			t.Errorf("gave up: %v", err)
		}
	})
}

func TestWatchStopsWhenInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	h := watchHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		writeRun(w, api.TestRunRunning)
	})
	if _, err := h.watch(ctx, "demo", false); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v", err)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	fn()
	_ = w.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
