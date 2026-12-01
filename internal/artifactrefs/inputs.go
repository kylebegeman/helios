package artifactrefs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/bootstrap"
	"github.com/kylebegeman/helios/internal/gitdeploy"
	"github.com/kylebegeman/helios/internal/host"
	"github.com/kylebegeman/helios/internal/kernel"
)

// Recovery uses these wire types. Refuse unknown kinds and fields: a newer
// definition might read a path that this reader cannot identify.
var journalInputs = map[string]func() any{
	app.DeployKind:              input[app.DeployInput],
	app.RollbackKind:            input[app.RollbackInput],
	app.GCKind:                  input[app.GCInput],
	app.RunKind:                 input[app.RunInput],
	app.RemoveKind:              input[app.RemoveInput],
	app.PreviewPinKind:          input[app.PreviewPinInput],
	app.PreviewPruneKind:        input[app.PreviewPruneInput],
	app.PointKind:               input[app.PointInput],
	app.DropKind:                input[app.DropInput],
	app.BackupKind:              input[app.BackupInput],
	app.StorageSweepKind:        input[app.StorageSweepInput],
	app.StorageKeepKind:         input[app.StorageAppInput],
	app.StoragePurgeKind:        input[app.StorageAppInput],
	app.MoveCaptureKind:         input[app.MoveCaptureInput],
	app.MoveStageKind:           input[app.MoveStageInput],
	app.MoveTestKind:            input[app.MoveStageInput],
	app.MoveCutoverKind:         input[app.MoveCutoverInput],
	app.MoveResumeKind:          input[app.MoveResumeInput],
	app.RecoverMachineKind:      input[app.RecoverMachineInput],
	app.RecoverAbandonKind:      input[app.RecoverCutoverInput],
	app.RecoverCutoverKind:      input[app.RecoverCutoverInput],
	app.DrillKind:               input[app.DrillInput],
	app.DrillSkipKind:           input[app.DrillSkipInput],
	app.CronHoldKind:            input[app.CronHoldInput],
	app.CronReleaseKind:         input[app.CronReleaseInput],
	app.RehearseKind:            input[app.RehearseInput],
	app.RestoreKind:             input[app.RestoreInput],
	gitdeploy.SignersAddKind:    input[gitdeploy.SignersAddInput],
	gitdeploy.SignersRemoveKind: input[gitdeploy.SignersRemoveInput],
	gitdeploy.RequireSignedKind: input[gitdeploy.RequireSignedInput],
	host.SetupKind:              input[host.Profile],
	host.MaintainKind:           input[host.MaintainInput],
	host.UpgradeKind:            input[host.UpgradeInput],
	kernel.ExerciseKind:         input[kernel.ExerciseInput],
	bootstrap.Kind:              input[bootstrap.Input],
}

func input[T any]() any { return new(T) }

func decodeInput(kind string, raw json.RawMessage) (any, error) {
	newInput, ok := journalInputs[kind]
	if !ok {
		return nil, fmt.Errorf("unrecognized operation kind %q", kind)
	}
	in := newInput()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return in, dec.Decode(in)
}

func fileInputs(in any, visit func(string) error) error {
	path := func(p string) error {
		if !filepath.IsAbs(p) || strings.ContainsRune(p, 0) {
			return errors.New("file input must be an absolute path")
		}
		return visit(p)
	}
	switch in := in.(type) {
	case *app.DeployInput:
		if err := path(in.Source); err != nil {
			return err
		}
		if in.Restore.Postgres != "" {
			if err := path(in.Restore.Postgres); err != nil {
				return err
			}
		}
		for _, volume := range slices.Sorted(maps.Keys(in.Restore.Volumes)) {
			if err := path(in.Restore.Volumes[volume]); err != nil {
				return err
			}
		}
	case *app.RehearseInput:
		return path(in.Source)
	case *app.MoveStageInput:
		return path(in.Source)
	case *host.UpgradeInput:
		return path(in.Path)
	case *bootstrap.Input:
		if in.TargetName == "" {
			return errors.New("missing bootstrap target")
		}
		if in.BinaryPath != "" {
			if err := path(in.BinaryPath); err != nil {
				return err
			}
		}
		// SSH accepts relative configuration paths. A managed input is
		// admitted only with its absolute content name in the journal.
		for _, p := range []string{in.Target.IdentityFile, in.Target.KnownHostsFile} {
			if filepath.IsAbs(p) {
				if err := path(p); err != nil {
					return err
				}
			}
		}
	case *kernel.ExerciseInput:
		if in.Dir == "" {
			return errors.New("missing exercise directory")
		}
		if filepath.IsAbs(in.Dir) {
			return path(in.Dir)
		}
	}
	return nil
}
