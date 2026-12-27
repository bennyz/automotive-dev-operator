//go:build linux

package buildapi

import (
	"context"
	"testing"
	"time"

	"github.com/centos-automotive-suite/automotive-dev-operator/internal/buildcontract"
)

// A workspace runs one extend at a time: two would both read the old duration,
// and one extension would be lost.
func TestWorkspaceLeaseExtendAsksTheAgentToExtendIt(t *testing.T) {
	api, agent := boardTestClient(t, "lease-1")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	run, err := api.ExtendWorkspaceLease(ctx, "dev", buildcontract.WorkspaceLeaseExtendRequest{ID: "extend-1", BySeconds: 7200})
	if err != nil || run.ID != "extend-1" {
		t.Fatalf("extend: %+v, %v", run, err)
	}
	agent.wantCommands(t, []string{"'/ado/workspace-agent' 'lease' 'extend' '--lease' 'lease-1' '--by' '7200'"}, nil)
	if agent.runs[0].Options.Exclusive != "lease extend" {
		t.Errorf("options = %+v, want one extend at a time", agent.runs[0].Options)
	}
}

func TestWorkspaceLeaseExtendRefusesBadRequests(t *testing.T) {
	for name, test := range map[string]struct {
		lease string
		req   buildcontract.WorkspaceLeaseExtendRequest
		want  string
	}{
		"no lease":   {"", buildcontract.WorkspaceLeaseExtendRequest{BySeconds: 3600}, "no Jumpstarter lease associated with this workspace"},
		"zero":       {"lease-1", buildcontract.WorkspaceLeaseExtendRequest{}, "bySeconds must be positive"},
		"negative":   {"lease-1", buildcontract.WorkspaceLeaseExtendRequest{BySeconds: -60}, "bySeconds must be positive"},
		"invalid ID": {"lease-1", buildcontract.WorkspaceLeaseExtendRequest{ID: "../x", BySeconds: 3600}, "invalid run ID"},
	} {
		t.Run(name, func(t *testing.T) {
			api, agent := boardTestClient(t, test.lease)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, err := api.ExtendWorkspaceLease(ctx, "dev", test.req)
			wantBadRequest(t, err, test.want)
			agent.wantCommands(t, nil, nil)
		})
	}
}
