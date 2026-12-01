package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
	"github.com/kylebegeman/helios/internal/state"
)

func deployRestoreFixture(t *testing.T) (Deploy, DeployInput) {
	t.Helper()
	d, in := deploySourceFixture(t)
	f := filepath.Join(in.Source, manifest.FileName)
	manifestBytes, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, append(manifestBytes, []byte("data:\n  postgres: {}\n  volumes: {files: {}, media: {}}\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	input := t.TempDir()
	in.Restore = Restore{Postgres: filepath.Join(input, "db"), Volumes: map[string]string{"files": filepath.Join(input, "files")}}
	for _, path := range []string{in.Restore.Postgres, in.Restore.Volumes["files"]} {
		if err := os.WriteFile(path, []byte("approved "+filepath.Base(path)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return d, in
}

func TestDeployRestoreApprovalBindsContentAndDestination(t *testing.T) {
	for _, change := range []string{"database", "volume", "destination", "omit"} {
		t.Run(change, func(t *testing.T) {
			d, in := deployRestoreFixture(t)
			reg := kernel.Registry{}
			reg.Add(d)
			e := kernel.New(d.Store, reg, "fixture")
			digest := func() string {
				t.Helper()
				raw, _ := json.Marshal(in)
				plan, err := e.PlanOnly(context.Background(), DeployKind, raw)
				if err != nil {
					t.Fatal(err)
				}
				return plan.Digest
			}
			approved := digest()
			switch change {
			case "database", "volume":
				path := in.Restore.Postgres
				if change == "volume" {
					path = in.Restore.Volumes["files"]
				}
				if err := os.WriteFile(path, []byte("reviewed "+filepath.Base(path)), 0600); err != nil {
					t.Fatal(err)
				}
			case "destination":
				in.Restore.Volumes = map[string]string{"media": in.Restore.Volumes["files"]}
			case "omit":
				in.Restore = Restore{}
			}
			if digest() == approved {
				t.Fatalf("%s changed without changing deploy approval", change)
			}
		})
	}
}

func TestDeployRestoreRefusesChangedInputBeforePublishingCapture(t *testing.T) {
	for _, role := range []string{"database", "volume"} {
		t.Run(role, func(t *testing.T) {
			d, in := deployRestoreFixture(t)
			raw, _ := json.Marshal(in)
			plan, err := d.Plan(context.Background(), raw)
			if err != nil {
				t.Fatal(err)
			}
			path := in.Restore.Postgres
			if role == "volume" {
				path = in.Restore.Volumes["files"]
			}
			if err := os.WriteFile(path, []byte("reviewed "+filepath.Base(path)), 0600); err != nil {
				t.Fatal(err)
			}
			if err := plan.Steps[0].Apply(context.Background(), io.Discard); err == nil {
				t.Fatal("changed input accepted")
			}
			if _, err := os.Stat(deploySourceDir(d.StateDir, "site", in.Revision)); !os.IsNotExist(err) {
				t.Fatalf("published incomplete capture: %v", err)
			}
		})
	}
}

func TestDeployRestoreUsesPrivateCaptureAcrossResume(t *testing.T) {
	d, in := deployRestoreFixture(t)
	ctx := context.Background()
	raw, _ := json.Marshal(in)
	reg := kernel.Registry{}
	reg.Add(d)
	e := kernel.New(d.Store, reg, "fixture")
	before, err := e.PlanOnly(ctx, DeployKind, raw)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := d.Plan(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.Steps[0].Apply(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	root := deploySourceDir(d.StateDir, "site", in.Revision)
	if err := os.RemoveAll(filepath.Dir(in.Restore.Postgres)); err != nil {
		t.Fatal(err)
	}
	after, err := e.PlanOnly(ctx, DeployKind, raw)
	if err != nil || after.Digest != before.Digest {
		t.Fatalf("lost approved plan on resume: %v %v", after, err)
	}
	resumed, err := d.Plan(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := readDeploySourceReservation(d.StateDir, in)
	if err != nil || stored == nil {
		t.Fatalf("missing restore reservation: %v", err)
	}
	dir := filepath.Join(root, "restore")
	inputs, err := stored.RestorePins.inputs(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{inputs.Postgres: "approved db", inputs.Volumes["files"]: "approved files"} {
		if filepath.Dir(path) != dir {
			t.Fatalf("data step input %q is outside its private capture", path)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("private %s contents = %q: %v", path, data, err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatalf("restore file is not private: %v %v", info, err)
		}
	}
	// Fail before touching Docker, even if a capture changes after replanning.
	volume := inputs.Volumes["files"]
	if err := os.Chmod(volume, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(volume, []byte("reviewed files"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Plan(ctx, raw); err == nil {
		t.Fatal("replanning accepted changed captured bytes")
	}
	for _, plan := range []*kernel.Plan{fresh, resumed} {
		found := false
		for _, s := range plan.Steps {
			if s.Name == "data" {
				found = true
				if err := s.Apply(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "restore") {
					t.Fatalf("data used an unverified capture: %v", err)
				}
			}
		}
		if !found {
			t.Fatal("deploy omitted data step")
		}
	}
}

func TestDeployRestoreRequiresDeclaredTargetsAndRegularInputs(t *testing.T) {
	for _, tc := range []string{"unknown volume", "directory", "link", "relative"} {
		t.Run(tc, func(t *testing.T) {
			d, in := deployRestoreFixture(t)
			switch tc {
			case "unknown volume":
				in.Restore.Volumes = map[string]string{"unlisted": in.Restore.Postgres}
			case "directory":
				in.Restore.Postgres = filepath.Dir(in.Restore.Postgres)
			case "link":
				link := filepath.Join(filepath.Dir(in.Restore.Postgres), "link")
				if err := os.Symlink(in.Restore.Postgres, link); err != nil {
					t.Fatal(err)
				}
				in.Restore.Postgres = link
			case "relative":
				in.Restore.Postgres = "fixture-dump"
			}
			raw, _ := json.Marshal(in)
			if _, err := d.Plan(context.Background(), raw); err == nil {
				t.Fatal("accepted invalid restore")
			}
		})
	}
}

// Stop after the real capture is journaled. The kernel must rebuild the
// same approved plan even when the caller's dump and archives are gone.
func TestDeployRestoreKernelRecoveryChecksOwnershipAndRecordedPins(t *testing.T) {
	for _, record := range []string{"approved", "legacy without checksums", "another operation"} {
		t.Run(record, func(t *testing.T) {
			d, in := deployRestoreFixture(t)
			definition := captureOnlyDeploy{d}
			reg := kernel.Registry{}
			reg.Add(definition)
			at := time.Now()
			engine := kernel.New(d.Store, reg, "first", kernel.WithClock(func() time.Time { return at }))
			raw, _ := json.Marshal(in)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var id string
			_, err := engine.Run(ctx, definition.Kind(), raw, func(e kernel.Event) {
				if e.Type == kernel.EventStepFinished && e.Step.Status == state.StepSucceeded {
					id = e.Operation
					cancel()
				}
			})
			if id == "" || err == nil {
				t.Fatalf("capture was not interrupted: %v", err)
			}
			stored, err := readDeploySourceReservation(d.StateDir, in)
			if err != nil || stored == nil {
				t.Fatalf("capture reservation: %v", err)
			}
			switch record {
			case "legacy without checksums":
				stored.RestorePins = nil
			case "another operation":
				stored.Operation = "foreign"
			}
			if err := writeRehearsalJSON(deploySourceReservationPath(d.StateDir, in), stored); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Dir(in.Restore.Postgres)); err != nil {
				t.Fatal(err)
			}
			next := kernel.New(d.Store, reg, "second", kernel.WithClock(func() time.Time { return at.Add(time.Minute) }))
			if n, err := next.Recover(context.Background(), func(kernel.Event) {}); n != 1 || err != nil {
				t.Fatalf("recovered %d: %v", n, err)
			}
			receipt, err := next.ReceiptOf(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if record == "approved" {
				if receipt.Status != state.Succeeded || receipt.Steps[0].Attempts != 1 {
					t.Fatalf("resume did not adopt the approved capture: %+v", receipt)
				}
			} else if receipt.Status != state.Failed {
				t.Fatalf("recovered with an invalid reservation: %+v", receipt)
			}
		})
	}
}
