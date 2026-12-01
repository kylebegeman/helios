// Package artifactrefs discovers local file inputs retained by an operation
// journal, its recovery reservations, and upgrade checkpoints. The caller owns
// the locks and may act on the absence of references only after a complete scan.
package artifactrefs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/state"
)

// Journal visits unfinished operations, operations finished after since, and
// recovery reservations under the directory of this existing SQLite journal.
func Journal(ctx context.Context, path string, since time.Time, visit func(path, reason string) error) error {
	store, err := openJournal(ctx, path)
	if err != nil {
		return fmt.Errorf("journal %s: %w", path, err)
	}
	defer store.Close()
	if err := operations(ctx, store, &since, visit); err != nil {
		return fmt.Errorf("journal %s: %w", path, err)
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	if err := reservations(ctx, root, store, visit); err != nil {
		return fmt.Errorf("recovery reservations for %s: %w", path, err)
	}
	return nil
}

// Checkpoints visits unfinished inputs in each existing upgrade state-*.db
// snapshot. A host that has never made a checkpoint has no directory yet.
func Checkpoints(ctx context.Context, dir string, visit func(path, reason string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("checkpoint directory %s must be a plain directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return matchingFiles(ctx, root, "state-*.db", func(name string) error {
		store, err := openJournal(ctx, filepath.Join(dir, name))
		if err != nil {
			return err
		}
		defer store.Close()
		return operations(ctx, store, nil, func(path, reason string) error {
			return visit(path, "upgrade checkpoint "+name+", "+reason)
		})
	})
}

func openJournal(ctx context.Context, path string) (*state.Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("journal must be a plain file")
	}
	store, err := state.OpenReadOnly(path)
	if err != nil {
		return nil, err
	}
	if err := store.CheckReadable(ctx); err != nil {
		store.Close()
		return nil, err
	}
	return store, nil
}

func operations(ctx context.Context, store *state.Store, since *time.Time, visit func(string, string) error) error {
	return store.VisitOperationInputs(ctx, state.OperationInputFilter{FinishedAfter: since}, func(id, kind string, status state.OperationStatus, raw json.RawMessage) error {
		in, err := decodeInput(kind, raw)
		if err != nil {
			return fmt.Errorf("read %s operation %s: %w", kind, id, err)
		}
		reason := "unfinished " + kind + " operation " + id
		if status.Final() {
			reason = "recently finished " + kind + " operation " + id
		}
		return fileInputs(in, func(path string) error { return visit(path, reason) })
	})
}

func reservations(ctx context.Context, root *os.Root, store *state.Store, visit func(string, string) error) error {
	for _, layout := range []struct{ kind, pattern string }{
		{app.DeployKind, "builds/.pending/*.json"},
		{app.RehearseKind, "rehearsals/.pending/*.json"},
		{app.MoveTestKind, "moves/*/tests/*.json"},
		{app.MoveStageKind, "locks/*.migration.json"},
	} {
		err := matchingFiles(ctx, root, layout.pattern, func(name string) error {
			data, err := readRecord(root, name)
			if err != nil {
				return err
			}
			reason := layout.kind + " recovery reservation " + name
			record := func(path string) error { return visit(path, reason) }
			switch layout.kind {
			case app.DeployKind:
				in, err := app.DeployReservationInput(ctx, name, data)
				if err != nil {
					return err
				}
				return fileInputs(&in, record)
			case app.RehearseKind:
				in, err := app.RehearsalReservationInput(name, data)
				if err != nil {
					return err
				}
				return fileInputs(&in, record)
			case app.MoveTestKind:
				appName := filepath.Base(filepath.Dir(filepath.Dir(name)))
				in, err := app.MoveTestReservationInput(appName, filepath.Base(name), data)
				if err != nil {
					return err
				}
				return fileInputs(&in, record)
			default:
				appName := strings.TrimSuffix(filepath.Base(name), ".migration.json")
				return moveFence(ctx, store, appName, data, visit)
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// The target fence keeps the handoff and revision but not the original
// checkout. A failed stage still owns that checkout while restoration is open.
func moveFence(ctx context.Context, store *state.Store, appName string, data []byte, visit func(string, string) error) error {
	owner, err := app.RestoringMoveOwner(appName, data)
	if err != nil || owner == nil {
		return err
	}
	found := false
	filter := state.OperationInputFilter{Kind: app.MoveStageKind, Target: appName}
	err = store.VisitOperationInputs(ctx, filter, func(id, kind string, _ state.OperationStatus, raw json.RawMessage) error {
		in, err := decodeInput(kind, raw)
		if err != nil {
			return fmt.Errorf("read move stage %s: %w", id, err)
		}
		stage := in.(*app.MoveStageInput)
		return fileInputs(stage, func(path string) error {
			if !owner(*stage) {
				return nil
			}
			found = true
			return visit(path, "restoring move fence for "+appName+", stage operation "+id)
		})
	})
	if err == nil && !found {
		return fmt.Errorf("restoring move fence for %s has no matching stage operation", appName)
	}
	return err
}
