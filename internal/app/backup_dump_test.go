package app

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
	"github.com/kylebegeman/helios/internal/manifest"
)

// Once the staged dump is published, restic will include it in a successful
// backup. Keep the last complete dump until its replacement is ready to read.
func TestDatabaseBackupPublishesOnlyACompleteDump(t *testing.T) {
	const password = "fixture-database-password"
	sec := newSecrets(t)
	m := recoveryManifest()
	m.Data = &manifest.Data{Postgres: &manifest.Postgres{User: "reader", Database: "orders"}}
	version, err := sec.Set(m.App, postgresPasswordName, password)
	if err != nil {
		t.Fatal(err)
	}
	// The running database still uses its revision's password after the current bundle changes.
	if _, err := sec.Set(m.App, postgresPasswordName, "unused-rotated-password"); err != nil {
		t.Fatal(err)
	}
	dockertest.New(t)
	engine, err := docker.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	dockerCLI(t, `
set -eu
test "$PGPASSWORD" = fixture-database-password
case " $* " in *fixture-database-password*) exit 2 ;; esac
case " $* " in *" pg_dump "*) ;; *) exit 3 ;; esac
case " $* " in *" -d orders "*) ;; *) exit 4 ;; esac
case " $* " in *" -U reader "*) ;; *) exit 5 ;; esac
case "$FIXTURE_DUMP" in
	complete) printf 'PGDMP\000fixture' ;;
	interrupted) printf partial; echo 'connection lost' >&2; exit 1 ;;
	empty) exit 0 ;;
esac`)
	const complete = "PGDMP\x00fixture"
	for _, result := range []string{"complete", "interrupted", "empty"} {
		t.Run(result, func(t *testing.T) {
			x := backingUp{b: Backup{Secrets: sec}, target: m.App, staging: t.TempDir()}
			path := filepath.Join(x.staging, "postgres.dump")
			want := "previous complete dump"
			if err := os.WriteFile(path, []byte(want), 0600); err != nil {
				t.Fatal(err)
			}
			if result == "complete" {
				want = complete
			}
			t.Setenv("FIXTURE_DUMP", result)
			err := x.dump(t.Context(), engine, &m, version, io.Discard)
			if (err == nil) != (result == "complete") {
				t.Errorf("dump result %s returned %v", result, err)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != want {
				t.Errorf("published dump %q, error %v", data, err)
			}
			files, err := os.ReadDir(x.staging)
			if err != nil || len(files) != 1 {
				t.Errorf("staged backup contains %v, error %v", files, err)
			}
		})
	}
}
