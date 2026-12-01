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

func TestDeployRequiresHostApprovalForElevatedWorkloads(t *testing.T) {
	for _, tc := range []struct {
		name, incoming, active, expectedApp string
		operator                            bool
		wantError                           string
	}{
		{name: "ordinary repository deployment", expectedApp: "site"},
		{name: "privileged workload", expectedApp: "site", incoming: ", privileged: true", wantError: "host operator"},
		{name: "added capability", expectedApp: "site", incoming: ", capabilities: [NET_BIND_SERVICE]", wantError: "host operator"},
		{name: "new code for existing elevated workload", expectedApp: "site", incoming: ", privileged: true", active: ", privileged: true", wantError: "host operator"},
		{name: "remove privileges from active app", expectedApp: "site", active: ", capabilities: [NET_BIND_SERVICE]", wantError: "host operator"},
		{name: "legacy request without authority", incoming: ", privileged: true", wantError: "host operator"},
		{name: "reviewed elevated deployment", incoming: ", privileged: true", operator: true},
		{name: "reviewed downgrade", active: ", privileged: true", operator: true},
		{name: "export changed apps", expectedApp: "other", wantError: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, in := deploySourceFixture(t)
			ctx := context.Background()
			source := func(image, extra string) []byte {
				return []byte("app: site\nworkloads:\n  worker: {kind: worker, image: fixture}\n  task: {kind: release, image: " + image + extra + "}\n")
			}
			if tc.active != "" {
				m, err := manifest.Parse(source("fixture:current", tc.active))
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				if err := d.Store.SaveRevision(ctx, state.Revision{App: "site", ID: "current", Status: state.RevisionActive, Manifest: raw}); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(in.Source, manifest.FileName), source("fixture:candidate", tc.incoming), 0600); err != nil {
				t.Fatal(err)
			}
			// Signer metadata and a commit id are present even in the denied requests.
			in.Commit, in.Signer = strings.Repeat("a", 40), "fixture signer"
			in.ExpectedApp, in.AllowElevated = tc.expectedApp, tc.operator
			raw, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Plan(ctx, raw)
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("wanted refusal containing %q, got %v", tc.wantError, err)
			}
		})
	}
}

func TestRecoverDeployChecksAuthorityOnThePrivateCapture(t *testing.T) {
	for _, tc := range []struct {
		name               string
		elevated, operator bool
		expectedApp        string
		wantError          string
	}{
		{"legacy elevated", true, false, "", ErrDeployNeedsOperator.Error()},
		{"repository elevated", true, false, "site", ErrDeployNeedsOperator.Error()},
		{"ordinary repository", false, false, "site", ""},
		{"operator approved", true, true, "", ""},
		{"approval absent from recorded plan", false, true, "", "plan changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, in := deploySourceFixture(t)
			if tc.elevated {
				if err := os.WriteFile(filepath.Join(in.Source, manifest.FileName), []byte("app: site\nworkloads: {worker: {kind: worker, image: fixture, privileged: true}}\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Seed an interrupted deployment after capture, including old journals
			// that could accept this source without recording operator approval.
			ctx := context.Background()
			in.AllowElevated, in.ExpectedApp = tc.elevated, tc.expectedApp
			seed, _ := json.Marshal(in)
			def := captureOnlyDeploy{d}
			reg := kernel.Registry{}
			reg.Add(def)
			engine := kernel.New(d.Store, reg, "new-daemon")
			view, err := engine.PlanOnly(ctx, def.Kind(), seed)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := def.Plan(ctx, seed)
			if err != nil {
				t.Fatal(err)
			}
			if err := plan.Steps[0].Apply(ctx, io.Discard); err != nil {
				t.Fatal(err)
			}
			capture, err := readDeploySourceReservation(d.StateDir, in)
			if err != nil || capture == nil {
				t.Fatalf("missing fixture capture: %v", err)
			}
			in.AllowElevated = tc.operator
			capture.Input, capture.Operation = in, "interrupted"
			if err := writeRehearsalJSON(deploySourceReservationPath(d.StateDir, in), capture); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(in.Source); err != nil {
				t.Fatal(err)
			}

			raw, _ := json.Marshal(in)
			saved, _ := json.Marshal(view)
			at := time.Now().Add(-time.Hour)
			if err := d.Store.CreateOperation(ctx, state.NewOperation{
				ID: capture.Operation, Kind: def.Kind(), Target: "site", Input: raw,
				Plan: saved, PlanDigest: view.Digest, Recovery: string(kernel.Resume),
				StepNames: []string{"capture-source"}, CreatedAt: at,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Store.Claim(ctx, capture.Operation, "previous-daemon", at, at.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if n, err := engine.Recover(ctx, func(kernel.Event) {}); n != 1 || err != nil {
				t.Fatalf("recovered %d: %v", n, err)
			}
			op, _, err := d.Store.Get(ctx, capture.Operation)
			want := state.Succeeded
			if tc.wantError != "" {
				want = state.Failed
			}
			if err != nil || op.Status != want || !strings.Contains(op.Error, tc.wantError) {
				t.Fatalf("recovery: %+v, %v", op, err)
			}
		})
	}
}
