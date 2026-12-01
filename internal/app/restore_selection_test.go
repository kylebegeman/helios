package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/restic"
)

func TestAppRestoreFetchSelectsAnExactSnapshotBeforeStaging(t *testing.T) {
	older := "deadbeef" + strings.Repeat("1", 56)
	newer := "aabbccdd" + strings.Repeat("2", 56)
	collision := "deadbeef" + strings.Repeat("3", 56)
	for _, tc := range []struct {
		name, asked, want, refusal string
		ids                        []string // oldest first, deliberately different from restic.Runner's order
	}{
		{"default takes newest", "", newer, "", []string{older, newer}},
		{"prefix takes requested older backup", "deadbeef", older, "", []string{older, newer}},
		{"unique six-character prefix", "deadbe", older, "", []string{older, newer}},
		{"ambiguous six-character prefix", "deadbe", "", "ambiguous", []string{older, collision}},
		{"full ID despite shared prefix", older, older, "", []string{older, collision}},
		{"ambiguous prefix", "deadbeef", "", "ambiguous", []string{older, collision}},
		{"absent ID", newer, "", "not found", []string{older}},
		{"empty repository", "latest", "", "no backups", nil},
		{"incomplete ID in latest inventory", "latest", "", "invalid snapshot ID", []string{"deadbeef"}},
		{"inventory unavailable", older, "", "listing failed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _ := recoveryFixture(t)
			def := RestoreDef{Store: r.Store, Secrets: r.Secrets, StateDir: r.StateDir}
			d := dockertest.New(t)
			staging := filepath.Join(r.StateDir, "restore", "hello")
			if err := os.MkdirAll(staging, 0o700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(staging, "previous-attempt")
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(recoveryManifest())
			if err != nil {
				t.Fatal(err)
			}
			var inventory []restic.Snapshot
			for i, id := range tc.ids {
				inventory = append(inventory, restic.Snapshot{ID: id, ShortID: short(id), Time: time.Unix(int64(i+1), 0)})
			}
			list, err := json.Marshal(inventory)
			if err != nil {
				t.Fatal(err)
			}
			var restored []string
			d.OnCreate = func(c dockertest.Container) {
				d.Update(c.Name, func(c *dockertest.Container) {
					c.ExitAfter = 1
					switch c.Cmd[0] {
					case "snapshots":
						c.Logs = string(list)
						if tc.name == "inventory unavailable" {
							c.ExitCode = 1
							c.Logs = "listing failed"
						}
					case "restore":
						restored = append(restored, c.Cmd[1])
						if err := os.WriteFile(filepath.Join(staging, "manifest.json"), body, 0o600); err != nil {
							t.Error(err)
						}
						c.Logs = `{"message_type":"summary","files_restored":1}`
					}
				})
			}
			raw, _ := json.Marshal(RestoreInput{App: "hello", Snapshot: tc.asked})
			plan, err := def.Plan(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			err = plan.Steps[0].Apply(ctx, io.Discard)
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) || len(restored) != 0 {
					t.Fatalf("restore must refuse before fetching files: error %v, restore calls %v", err, restored)
				}
				if _, err := os.Stat(marker); err != nil {
					t.Fatal("refused selection replaced staging:", err)
				}
				return
			}
			if err != nil || !slices.Equal(restored, []string{tc.want}) {
				t.Fatalf("fetched %v, want exact snapshot %s: %v", restored, tc.want, err)
			}
			pin, err := readRestoreSnapshot(staging, "")
			if err != nil || pin.ID != tc.want {
				t.Fatalf("incorrect pin: %+v, %v", pin, err)
			}
		})
	}
}

func TestAppRestoreResumeRefusesAnInexactOrDifferentPin(t *testing.T) {
	r, _ := recoveryFixture(t)
	def := RestoreDef{Store: r.Store, Secrets: r.Secrets, StateDir: r.StateDir}
	staging := filepath.Join(r.StateDir, "restore", "hello")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	full := strings.Repeat("a", 64)
	for _, tc := range []struct{ asked, pin string }{
		{"latest", full[:8]}, {full, strings.Repeat("b", 64)}, {full[:8], strings.Repeat("b", 64)},
	} {
		t.Run(tc.asked+"-"+short(tc.pin), func(t *testing.T) {
			if err := writeRestoreSnapshot(staging, &restic.Snapshot{ID: tc.pin}, ""); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(RestoreInput{App: "hello", Snapshot: tc.asked})
			plan, err := def.Plan(context.Background(), raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := plan.Steps[1].Apply(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "pinned snapshot") {
				t.Fatalf("resumed data step passed an invalid pin to its restore: %v", err)
			}
		})
	}
}
