package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/kylebegeman/helios/internal/artifactgc"
	"github.com/kylebegeman/helios/internal/host"
)

func newArtifacts(a *app) *cobra.Command {
	var apply bool
	group := &cobra.Command{Use: "artifacts", Short: "Inspect and clean up cached target uploads."}
	run := func(cmd *cobra.Command, _ []string) error {
		r, scanErr := artifactgc.Inspect(cmd.Context(), a.stateDir, filepath.Join(host.LibDir, "checkpoints"), time.Now(), apply)
		if r == nil {
			return scanErr
		}
		if a.json {
			if err := json.NewEncoder(a.stdout).Encode(r); err != nil {
				return err
			}
		} else {
			fmt.Fprintf(a.stdout, "%s (%d bytes)\n", r.LegacyPolicy, r.LegacyBytes)
			for _, o := range r.Objects {
				fmt.Fprintf(a.stdout, "%s  %s  %d bytes  %s\n", o.Action, o.Name, o.Bytes, strings.Join(o.Reasons, "; "))
			}
			fmt.Fprintf(a.stdout, "%d bytes in managed cache, %d eligible, %d removed.\n", r.ManagedBytes, r.EligibleBytes, r.RemovedBytes)
		}
		return scanErr
	}
	status := &cobra.Command{Use: "status", Short: "Show cache sizes, ownership holds and cleanup eligibility.", Args: cobra.NoArgs, RunE: run}
	cleanup := &cobra.Command{Use: "cleanup", Short: "List uploads eligible for removal after seven days.", Args: cobra.NoArgs, RunE: run}
	cleanup.Flags().BoolVar(&apply, "apply", false, "remove eligible objects after rechecking their journals")
	group.AddCommand(status, cleanup)
	return group
}
