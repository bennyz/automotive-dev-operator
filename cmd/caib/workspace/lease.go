package workspace

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/centos-automotive-suite/automotive-dev-operator/cmd/caib/clilog"
	buildapiclient "github.com/centos-automotive-suite/automotive-dev-operator/internal/buildapi/client"
	"github.com/centos-automotive-suite/automotive-dev-operator/internal/buildcontract"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

func newLeaseCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "lease", Short: "Manage a workspace's Jumpstarter lease"}
	extend := &cobra.Command{
		Use:   "extend <name> --by <duration>",
		Short: "Move the end of a workspace's Jumpstarter lease later",
		Long: `Extend moves the end of the Jumpstarter lease associated with the workspace
later by --by, and prints when the lease now ends. A lease that has ended
cannot be extended. The extend is a workspace run, so an interrupted one can be
reattached with caib workspace exec --run. A workspace runs one at a time.

Examples:
  # Keep the board for two more hours
  caib workspace lease extend my-app --by 2h

  # Keep it for another 30 minutes
  caib workspace lease extend my-app --by 30m`,
		Args: cobra.ExactArgs(1),
		Run:  runLeaseExtend,
	}
	extend.Flags().Duration("by", 0, "how much later the lease ends, such as 30m or 2h (required)")
	_ = extend.MarkFlagRequired("by")
	cmd.AddCommand(extend)
	return cmd
}

func runLeaseExtend(cmd *cobra.Command, args []string) {
	requireServer()
	name := args[0]
	by, _ := cmd.Flags().GetDuration("by")
	if by <= 0 || by%time.Second != 0 {
		handleError(fmt.Errorf("--by must be a positive whole number of seconds, such as 30m or 2h"))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	req := buildcontract.WorkspaceLeaseExtendRequest{ID: uuid.NewString(), BySeconds: int64(by / time.Second)}
	clilog.Statusf("Run: %s (reattach: caib workspace exec %s --run %s)\n", req.ID, name, req.ID)
	err := createRun(ctx, withRunClient, time.Second, func(ctx context.Context, client *buildapiclient.Client) error {
		_, err := client.ExtendWorkspaceLease(ctx, name, req)
		return err
	})
	if err != nil {
		stop()
		handleError(fmt.Errorf("lease extend failed: %w", err))
	}
	followRunAndExit(ctx, stop, name, req.ID, 0)
}
