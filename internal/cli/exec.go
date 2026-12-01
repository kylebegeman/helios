package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	apps "github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/ui"
)

// execInteractiveCapability is what a target needs to be told to read
// its standard input; a target without it always reads it.
const execInteractiveCapability = "exec.interactive.v1"

// stdinIsTerminal reports whether someone may be typing at this process.
var stdinIsTerminal = func() bool { return ui.IsTerminal(os.Stdin) }

func newExec(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "exec <app> [workload] -- <command...>",
		Short: "Run a command inside a workload's container.",
		Long: `Run a command inside a workload's container.

At a terminal, the command reads what is typed there. Anywhere else, as in
a script piped to bash -s, the command's standard input is empty, so the
script keeps its next lines. -i hands the command this standard input.

  helios exec site -- sh
  helios exec -i site -- sh -c 'cat > /data/import.csv' < import.csv`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			dash := cmd.ArgsLenAtDash()
			if dash < 1 || dash > 2 {
				return fmt.Errorf("give the app, optionally the workload, then -- and the command")
			}
			target, command := args[:dash], args[dash:]
			if len(command) == 0 {
				return fmt.Errorf("nothing to run after --")
			}
			ctx := cmd.Context()
			unlock, err := a.acquireDataAccess(ctx, target[0])
			if err != nil {
				return err
			}
			defer unlock()
			ref, err := a.resolveContainer(ctx, target[0], optional(target, 1))
			if err != nil {
				return err
			}
			dockerBin, err := exec.LookPath("docker")
			if err != nil {
				return err
			}
			container, err := ref.inspectID(ctx, dockerBin)
			if err != nil {
				return err
			}
			argv := []string{"exec"}
			var stdin io.Reader
			if execReadsStdin(cmd) {
				argv, stdin = append(argv, "-i"), os.Stdin
				// docker's -t is the command's input as well as its output:
				// docker refuses -i -t when this stdin is no terminal, and -t
				// without -i leaves the command waiting on input nobody can
				// type, where it would otherwise read an empty input and go on.
				if a.tty && stdinIsTerminal() {
					argv = append(argv, "-t")
				}
			}
			argv = append(append(argv, container), command...)
			return a.runDataCommand(ctx, dockerBin, argv, os.Environ(), stdin)
		},
	}
	cmd.Flags().BoolP("interactive", "i", false, "keep standard input open for the command, as docker exec -i does")
	return cmd
}

// execReadsStdin reports whether exec hands the command this standard
// input: when -i asks, or when someone may be typing it. Otherwise a
// script piped to a shell would lose the lines after the exec.
func execReadsStdin(cmd *cobra.Command) bool {
	interactive, _ := cmd.Flags().GetBool("interactive")
	return interactive || stdinIsTerminal()
}

// Resolve the active revision and keep the shared lock through the command.
func (a *app) acquireDataAccess(ctx context.Context, appName string) (func(), error) {
	return apps.AcquireDataAccess(ctx, filepath.Join(a.stateDir, "state.db"), appName)
}

type workloadContainer struct {
	name, app, workload, revision string
}

var fullContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (c workloadContainer) verifiedID(id string, labels map[string]string) (string, error) {
	if !fullContainerID.MatchString(id) || labels[docker.LabelOwner] != docker.OwnerValue ||
		labels[docker.LabelApp] != c.app || labels[docker.LabelWorkload] != c.workload || labels[docker.LabelRevision] != c.revision {
		return "", fmt.Errorf("container %q does not match the expected identity for %s/%s", c.name, c.app, c.workload)
	}
	return id, nil
}

// Inspect with the same Docker CLI and context used for exec. Request only
// the ID and labels so the container's environment never enters the output.
func (c workloadContainer) inspectID(ctx context.Context, binary string) (string, error) {
	output, err := exec.CommandContext(ctx, binary, "container", "inspect", "--format", "{{.Id}}\n{{json .Config.Labels}}", "--", c.name).Output()
	if err != nil {
		return "", fmt.Errorf("inspect container %q: %w", c.name, err)
	}
	id, raw, ok := strings.Cut(string(output), "\n")
	var labels map[string]string
	if !ok || json.Unmarshal([]byte(raw), &labels) != nil {
		return "", fmt.Errorf("invalid Docker inspection for container %q", c.name)
	}
	return c.verifiedID(id, labels)
}

func (a *app) runDataCommand(ctx context.Context, binary string, args, env []string, stdin io.Reader) error {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Env = stdin, a.stdout, a.stderr, env
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return quietError{code: exit.ExitCode()}
	}
	return err
}
