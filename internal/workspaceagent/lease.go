package workspaceagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"time"

	"github.com/centos-automotive-suite/automotive-dev-operator/internal/buildcontract"
)

const (
	// leaseWarning is how long before the end of the lease deploys warn of it.
	leaseWarning = 15 * time.Minute
	// leaseWait bounds how long a deploy waits to learn when the lease ends.
	leaseWait = 10 * time.Second
)

var errLeaseUsage = errors.New("usage: workspace-agent lease extend --lease LEASE --by SECONDS")

// LeaseExtend returns the command of a run that makes lease end bySeconds
// later.
func LeaseExtend(lease string, bySeconds int64) string {
	return buildcontract.ShellCommand(Binary, "lease", "extend", "--lease", lease, "--by", strconv.FormatInt(bySeconds, 10))
}

// Lease is the agent's lease subcommand: what a run with the command above
// does, as the run's process.
func Lease(args []string) error {
	if len(args) == 0 || args[0] != "extend" {
		return errLeaseUsage
	}
	flags := flag.NewFlagSet("extend", flag.ContinueOnError)
	name := flags.String("lease", "", "Jumpstarter lease to extend")
	by := flags.Int64("by", 0, "how many seconds later the lease ends")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *name == "" || *by <= 0 || flags.NArg() > 0 {
		return errLeaseUsage
	}
	// Whether the lease has ended is for Jumpstarter to say, which refuses to
	// change one that has: jmp shows a lease that was released before it began
	// like one that waits for a board.
	extended, err := askJmp(context.Background(), boardWait, "extend", "lease", *name, strconv.FormatInt(*by, 10))
	if err != nil {
		return fmt.Errorf("extending lease %s: %w", *name, err)
	}
	if extended.ends.IsZero() {
		fmt.Printf("Lease %s waits for a board and now lasts %s once it has one\n", *name, extended.lasts)
		return nil
	}
	fmt.Printf("Lease %s now ends at %s\n", *name, extended.end())
	return nil
}

// warnLeaseEnds warns when the lease ends soon, and says how to extend it.
func (b *board) warnLeaseEnds(ctx context.Context, tunnel tunnelMessage) error {
	// jmp takes longer to answer than a small deploy, so it is only asked once
	// the known end is near. That end is never too late, unless somebody
	// shortened the lease since: extending it only moves the end away.
	if time.Until(tunnel.LeaseEnds) > leaseWarning {
		return nil
	}
	// The lease has its board, or there would be no tunnel, so it has an end.
	current, err := askJmp(ctx, leaseWait, "get", "leases", b.lease)
	if err != nil {
		return err
	}
	if time.Until(current.ends) <= leaseWarning {
		_, _ = fmt.Fprintf(b.log, "Warning: lease %s ends at %s; to extend it: caib workspace lease extend %s --by 1h\n", b.lease, current.end(), b.workspace)
	}
	tunnel.LeaseEnds = current.ends
	return b.agent.call(ctx, http.MethodPut, "/tunnel", tunnel, nil)
}

// leaseTerm is how long a lease lasts.
type leaseTerm struct {
	lasts time.Duration
	// ends is zero for a lease that waits for its board: it begins with it.
	ends time.Time
}

func (l leaseTerm) end() string {
	return fmt.Sprintf("%s, in %s", l.ends.UTC().Format("2006-01-02 15:04:05 MST"), max(time.Until(l.ends), 0).Round(time.Second))
}

// askJmp runs a jmp command that prints a lease, and returns that lease.
func askJmp(ctx context.Context, wait time.Duration, command ...string) (leaseTerm, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, wait, fmt.Errorf("no answer from jmp within %s", wait))
	defer cancel()
	jmp := exec.CommandContext(ctx, "jmp", append(command, "-o", "json")...)
	var said bytes.Buffer
	jmp.Stderr = &said
	jmp.WaitDelay = time.Second
	answer, err := jmp.Output()
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return leaseTerm{}, withOutput(err.Error(), said.Bytes())
	}
	current, err := parseLease(answer)
	if err != nil {
		return leaseTerm{}, fmt.Errorf("unexpected answer from jmp: %w", err)
	}
	return current, nil
}

// parseLease reads a lease from jmp's JSON.
func parseLease(data []byte) (leaseTerm, error) {
	var answer struct {
		// Duration is how many seconds the lease lasts in all.
		Duration float64 `json:"duration"`
		// BeginTime is when a scheduled lease was asked to begin. It lasts
		// from then, even if its board was late.
		BeginTime *time.Time `json:"begin_time"`
		// EffectiveBeginTime is when the lease got its board.
		EffectiveBeginTime *time.Time `json:"effective_begin_time"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return leaseTerm{}, err
	}
	if answer.Duration <= 0 {
		return leaseTerm{}, fmt.Errorf("a lease that lasts %v seconds", answer.Duration)
	}
	lasts := time.Duration(answer.Duration * float64(time.Second))
	switch {
	case answer.BeginTime != nil:
		return leaseTerm{lasts, answer.BeginTime.Add(lasts)}, nil
	case answer.EffectiveBeginTime != nil:
		return leaseTerm{lasts, answer.EffectiveBeginTime.Add(lasts)}, nil
	default:
		return leaseTerm{lasts: lasts}, nil
	}
}
