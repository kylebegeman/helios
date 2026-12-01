package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/manifest"
)

func TestDeployApprovalBindsTheManifestAndCommit(t *testing.T) {
	for _, change := range []string{"manifest contents", "commit"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			deploy, input := deploySourceFixture(t)
			input.Commit = strings.Repeat("1", 40)
			const changedManifest = "app: site\nworkloads:\n  web: {kind: worker, image: alpine, env: {FLAVOR: next}}\n"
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
		})
	}
}
