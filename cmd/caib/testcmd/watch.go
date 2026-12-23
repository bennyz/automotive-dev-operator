package testcmd

import (
	"context"
	"time"

	"github.com/centos-automotive-suite/automotive-dev-operator/cmd/caib/clilog"
	caibcommon "github.com/centos-automotive-suite/automotive-dev-operator/cmd/caib/common"
	"github.com/centos-automotive-suite/automotive-dev-operator/cmd/caib/logstream"
	buildapiclient "github.com/centos-automotive-suite/automotive-dev-operator/internal/buildapi/client"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/buildcontract"
)

// watch reports a run's progress until the run has finished.
func (h *Handler) watch(ctx context.Context, name string, followLogs bool) (*buildcontract.TestRun, error) {
	logs := &logstream.State{}
	logs.LineHandler = func(line string) {
		if line == buildcontract.LogStreamCompleted {
			logs.Completed = true
		}
	}
	var lastPhase, lastLogError string
	var outageStart time.Time
	for {
		run, err := h.getTestRun(ctx, name)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err == nil:
			outageStart = time.Time{}
			if phase := describePhase(run); phase != lastPhase && !run.Phase.Finished() {
				clilog.Infof("status: %s\n", phase)
				lastPhase = phase
			}
			// A finished run gets here too, for what came after the last stream.
			if followLogs && !logs.Completed && run.TaskRunName != "" {
				if err := h.streamLogs(ctx, name, logs); err != nil && ctx.Err() == nil && err.Error() != lastLogError {
					clilog.Warnf("cannot read the logs of test run %s: %v\n", name, err)
					lastLogError = err.Error()
				}
			}
			if run.Phase.Finished() {
				return run, nil
			}
		case !caibcommon.IsTransientError(err):
			return nil, err
		case outageStart.IsZero():
			outageStart = time.Now()
			clilog.Warnf("cannot read test run %s, trying again: %v\n", name, err)
		case time.Since(outageStart) > h.giveUpAfter:
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(h.pollInterval):
		}
	}
}

func (h *Handler) getTestRun(ctx context.Context, name string) (*buildcontract.TestRun, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var run *buildcontract.TestRun
	err := h.api(func(client *buildapiclient.Client) (err error) {
		run, err = client.GetTestRun(ctx, name)
		return err
	})
	return run, err
}

// streamLogs prints a run's logs from where the last stream ended.
func (h *Handler) streamLogs(ctx context.Context, name string, state *logstream.State) error {
	return h.api(func(client *buildapiclient.Client) error {
		body, err := client.TestRunLogs(ctx, name, state.StartTime)
		if err != nil {
			return err
		}
		defer func() { _ = body.Close() }()
		return logstream.StreamLogs(logstream.LogWriter(), body, state)
	})
}
