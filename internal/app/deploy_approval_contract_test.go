package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
)

func TestDeployApprovalBindsTheManifestAndCommit(t *testing.T) {
	for _, change := range []string{"manifest contents", "manifest selection", "commit"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			deploy, input := deploySourceFixture(t)
			input.Commit = strings.Repeat("1", 40)
			const changedManifest = "app: site\nworkloads:\n  web: {kind: worker, image: alpine, env: {FLAVOR: next}}\n"
			const alternate = "candidate.yaml"
			if change == "manifest selection" {
				// Both names select identical bytes already in the approved tree.
				input.Manifest = manifest.FileName
				data, err := os.ReadFile(filepath.Join(input.Source, input.Manifest))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(input.Source, alternate), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			registry := kernel.Registry{}
			registry.Add(deploy)
			engine := kernel.New(deploy.Store, registry, "fixture")
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			approved, err := engine.PlanOnly(ctx, DeployKind, raw)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "commit":
				// Exported source can have identical bytes at distinct commits.
				input.Commit = strings.Repeat("1", 39) + "2"
			case "manifest selection":
				input.Manifest = alternate
			case "manifest contents":
				path := filepath.Join(input.Source, manifest.FileName)
				if err := os.WriteFile(path, []byte(changedManifest), 0600); err != nil {
					t.Fatal(err)
				}
			}
			raw, err = json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			_, err = engine.RunExpecting(ctx, DeployKind, raw, approved.Digest, func(kernel.Event) {
				t.Fatalf("stale approval for changed %s started an operation", change)
			})
			if !errors.Is(err, kernel.ErrPlanChanged) {
				t.Fatalf("applying stale approval: %v", err)
			}
			if ops, err := deploy.Store.List(ctx, 1); err != nil || len(ops) != 0 {
				t.Fatalf("stale approval left an operation: %v, %v", ops, err)
			}
			// Replanning the changed input must still produce a usable capture.
			reviewed, err := deploy.Plan(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := reviewed.Steps[0].Apply(ctx, io.Discard); err != nil {
				t.Fatalf("capture newly reviewed source: %v", err)
			}
		})
	}
}
