package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/secrets"
)

func TestRecoveryRefusesDifferentKeysUnderTheSameNamesAndVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   string
		current string
	}{
		{"historical key differs", "old-target", "new-source"},
		{"current key differs", "old-source", "new-target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, source := recoveryFixture(t)
			for _, set := range []struct {
				store  *secrets.Store
				values []string
			}{{source, []string{"old-source", "new-source"}}, {r.Secrets, []string{tc.first, tc.current}}} {
				for _, v := range set.values {
					if _, err := set.store.Set("hello", "DATA_KEY", v); err != nil {
						t.Fatal(err)
					}
				}
			}
			in := recoveryInput(false)
			x := &machineRecovering{r: r, in: in, dir: RecoveryDirectory(r.StateDir, in.ID)}
			if err := os.MkdirAll(x.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			sourceID, err := targetRecoveryIdentity(source)
			if err != nil {
				t.Fatal(err)
			}
			targetID, err := targetRecoveryIdentity(r.Secrets)
			if err != nil {
				t.Fatal(err)
			}
			mapping, err := resealRecoverySecrets(source.Dir, x.stagedSecrets().Dir, sourceID, targetID)
			if err != nil {
				t.Fatal(err)
			}
			if err := x.installAppSecrets(&machineRecoveryRecord{SecretVersions: mapping}); err == nil {
				t.Fatal("recovery adopted target keys that cannot open the source data")
			}
			for i, want := range []string{tc.first, tc.current} {
				if got, err := r.Secrets.Load("hello", i+1); err != nil || got["DATA_KEY"] != want {
					t.Fatalf("the target's key changed in version %d", i+1)
				}
			}
		})
	}
}

func TestRecoveryChecksTargetAppKeysBeforePlanning(t *testing.T) {
	r, _ := recoveryFixture(t)
	if _, err := r.Secrets.Set("hello", "DATA_KEY", "target-value"); err != nil {
		t.Fatal(err)
	}
	in := recoveryInput(false)
	raw, _ := json.Marshal(in)
	if _, err := r.Plan(context.Background(), raw); err == nil || !strings.Contains(err.Error(), "no app secrets") {
		t.Fatalf("real recovery accepted a target app key: %v", err)
	}
	if _, err := os.Stat(RecoveryDirectory(r.StateDir, in.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused plan created a recovery workspace: %v", err)
	}
	in = recoveryInput(true)
	raw, _ = json.Marshal(in)
	if _, err := r.Plan(context.Background(), raw); err != nil {
		t.Fatalf("private rehearsal refused beside existing app secrets: %v", err)
	}
}

func TestRecoveryChecksEveryTargetHistoryBeforeInstallingAnyApp(t *testing.T) {
	r, source := recoveryFixture(t)
	in := recoveryInput(false)
	x := machineRecovering{r: r, in: in, dir: RecoveryDirectory(r.StateDir, in.ID)}
	if err := os.MkdirAll(x.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"alpha", "beta", "gamma", "omega"} {
		if _, err := source.Set(app, "DATA_KEY", "source-key"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Secrets.Set("omega", "DATA_KEY", "target-key"); err != nil {
		t.Fatal(err)
	}
	sourceID, err := targetRecoveryIdentity(source)
	if err != nil {
		t.Fatal(err)
	}
	targetID, err := targetRecoveryIdentity(r.Secrets)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := resealRecoverySecrets(source.Dir, x.stagedSecrets().Dir, sourceID, targetID)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.installAppSecrets(&machineRecoveryRecord{SecretVersions: versions}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("installed conflicting recovery: %v", err)
	}
	got, err := r.Secrets.Apps()
	if err != nil || !slices.Equal(got, []string{"omega"}) {
		t.Fatalf("a refused recovery installed some app histories: %v, %v", got, err)
	}
}
