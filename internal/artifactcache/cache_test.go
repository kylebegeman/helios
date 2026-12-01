package artifactcache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestManagedInputsFollowAliasesAndIgnoreUnrelatedFields(t *testing.T) {
	dir := t.TempDir()
	object := filepath.Join(dir, Directory, "binary-"+strings.Repeat("0", 64))
	if err := os.MkdirAll(object, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(object, "payload")
	if err := os.WriteFile(target, []byte("binary"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "candidate")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"path": link, "source": 123, "restore": false})
	if paths := Inputs("host.upgrade", raw); !slices.Equal(paths, []string{link}) {
		t.Fatalf("missing managed upgrade: %v", paths)
	}
	// Aliases in a state's parents are valid. A journal symlink would put the
	// daemon's operation lock beside a different path than the collector locks.
	journal := filepath.Join(dir, "state.db")
	if err := os.WriteFile(journal, nil, 0600); err != nil {
		t.Fatal(err)
	}
	owner, err := Identify(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := Register(object, filepath.Base(object), owner, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := CheckOwner(journal, link); err == nil {
		t.Fatal("accepted mutable alias without a managed content name in the receipt")
	}
	if err := CheckOwner(journal, target); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	alias := filepath.Join(other, "state.db")
	if err := os.Symlink(journal, alias); err != nil {
		t.Fatal(err)
	}
	if err := CheckOwner(alias, target); err == nil {
		t.Fatal("accepted journal symlink with a different operation lock")
	}
}
