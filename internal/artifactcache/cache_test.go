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
	if err := Use(t.Context(), journal, link, false, time.Now()); err == nil {
		t.Fatal("accepted mutable alias without a managed content name in the receipt")
	}
	used := time.Now().Add(time.Hour)
	if err := Use(t.Context(), journal, target, false, used); err != nil {
		t.Fatal(err)
	}
	record, err := Read(object)
	if err != nil || !record.LastUsed.Equal(used) {
		t.Fatalf("admission did not refresh grace: %s, %v", record.LastUsed, err)
	}
	other := t.TempDir()
	alias := filepath.Join(other, "state.db")
	if err := os.Symlink(journal, alias); err != nil {
		t.Fatal(err)
	}
	if err := Use(t.Context(), alias, target, false, time.Now()); err == nil {
		t.Fatal("accepted journal symlink with a different operation lock")
	}
	if err := os.Rename(journal, journal+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Use(t.Context(), journal, target, false, used); err == nil {
		t.Fatal("new admission used the previous journal's registration")
	}
	if err := Use(t.Context(), journal, target, true, used); err != nil {
		t.Fatal("restored checkpoint could not resume at its registered location:", err)
	}
	record, err = Read(object)
	if err != nil || len(record.Owners) != 2 || !slices.Contains(record.Owners, owner) {
		t.Fatalf("replay lost the unavailable owner: %+v %v", record, err)
	}

}
