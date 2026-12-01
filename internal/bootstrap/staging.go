package bootstrap

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kylebegeman/helios/internal/compat"
	"github.com/kylebegeman/helios/internal/remote"
	"github.com/kylebegeman/helios/internal/version"
)

func verifyCandidate(in Input, query func(string) ([]byte, error)) error {
	data, err := query("capabilities")
	if err != nil {
		return err
	}
	var c compat.Info
	if json.Unmarshal(data, &c) != nil || c.MachineID != in.Target.MachineID {
		return errors.New("binary capabilities or machine identity are incompatible")
	}
	persisted := c.StateVersion
	if c.PersistedStateVersion != nil {
		persisted = *c.PersistedStateVersion
	}
	if err := c.AcceptsState(persisted); err != nil {
		return fmt.Errorf("binary compatibility: %w", err)
	}
	data, err = query("version")
	if err != nil {
		return err
	}
	var v version.Info
	if json.Unmarshal(data, &v) != nil || v.Version != in.Profile.Helios.Version || v.OS != "linux" || v.Arch != in.Arch {
		return errors.New("binary does not match profile version and target platform")
	}
	return nil
}

// One SSH session owns the private stage. The first size bytes of stdin are
// the upload. EOF without the final publish line discards it, including on
// cancellation or an incompatible response. The candidate never reads stdin.
func (d Definition) installStaged(ctx context.Context, in Input, file *os.File, checksum string, log io.Writer) (err error) {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	binary := in.Target.Binary
	if binary == "" {
		binary = "/usr/local/bin/bedrock"
	}
	script := remote.Shell("sh", "-c", stageScript, "bootstrap", binary, checksum, strconv.FormatInt(info.Size(), 10))
	if in.Target.Sudo {
		script = "sudo -n -- " + script
	}
	cmd, err := d.Transport.Command(ctx, in.Target, script)
	if err != nil {
		return err
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	// Let the owning shell see EOF and run its cleanup trap on cancellation.
	// A broken SSH connection must not keep the client waiting indefinitely.
	cmd.Cancel = input.Close
	cmd.WaitDelay = 25 * time.Second
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer output.Close()
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		input.Close()
		output.Close()
		if waitErr := cmd.Wait(); waitErr != nil && err == nil {
			err = waitErr
		}
	}()
	if _, err := io.CopyN(input, file, info.Size()); err != nil {
		return fmt.Errorf("stage bootstrap binary: %w", err)
	}
	responses := bufio.NewReader(output)
	if ready, err := responses.ReadSlice('\n'); err != nil || string(ready) != "ready\n" {
		return errors.New("target could not stage the pinned bootstrap binary; check the install receipt")
	}
	if err := verifyCandidate(in, func(command string) ([]byte, error) {
		if _, err := io.WriteString(input, command+"\n"); err != nil {
			return nil, err
		}
		line, err := responses.ReadSlice('\n')
		if err != nil {
			return nil, fmt.Errorf("read staged %s response size: %w", command, err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(line)))
		if err != nil || n < 0 || n > maxRemoteResponse {
			return nil, errors.New("invalid staged response size")
		}
		b := make([]byte, n)
		_, err = io.ReadFull(responses, b)
		return b, err
	}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = io.WriteString(input, "publish\n")
	return err
}

// Stage on the destination filesystem, even if the final directory still
// needs creating. ln into the parent atomically claims the candidate's basename
// without replacing a concurrently installed binary.
const stageScript = `set -eu
umask 077
binary=$1
want=$2
size=$3
parent=$(dirname "$binary")
ancestor=$parent
while ! test -d "$ancestor"; do ancestor=$(dirname "$ancestor"); done
work=$(mktemp -d "$ancestor/.helios-bootstrap.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM PIPE
mkdir "$work/bin"
candidate="$work/bin/$(basename "$binary")"
head -c "$size" > "$candidate"
check() { test "$(sha256sum < "$1" | cut -d ' ' -f 1)" = "$want"; }
existing() {
 test -f "$binary" && check "$binary" || {
   printf 'Target already has a different helios build; use helios upgrade first.\n' >&2
   exit 1
 }
}
if test -e "$binary" || test -L "$binary"; then existing; fi
check "$candidate"
chmod 755 "$candidate"
printf 'ready\n'
for query in capabilities version; do
 IFS= read -r decision && test "$decision" = "$query" || exit 1
 (ulimit -f 2048; exec timeout -k 2 20 "$candidate" "$query" --json) </dev/null > "$work/.response" 2>/dev/null
 wc -c < "$work/.response"
 cat "$work/.response"
done
IFS= read -r decision && test "$decision" = publish || exit 1
check "$candidate"
if test -e "$binary" || test -L "$binary"; then
 existing
 chmod 755 "$binary"
else
 test -d "$parent" || (umask 022; mkdir -p "$parent")
 ln "$candidate" "$parent/" || { existing; chmod 755 "$binary"; }
fi
printf 'Pinned binary verified and installed.\n' >&2`
