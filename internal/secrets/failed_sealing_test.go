package secrets

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFailedSealingKeepsTheLastReadableVersion(t *testing.T) {
	store := newStore(t)
	if _, _, _, err := store.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("notes", "TOKEN", "initial"); err != nil {
		t.Fatal(err)
	}
	// A storage failure writing the next ciphertext must leave version one
	// readable and let a subsequent rotation publish version two in full.
	path := filepath.Join(store.Dir, "notes", "v2.age")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("notes", "TOKEN", "rotated"); err == nil {
		t.Fatal("reported success for an unwritable sealed version")
	}
	values, version, err := store.LoadCurrent("notes")
	if err != nil || version != 1 || values["TOKEN"] != "initial" {
		t.Fatal("failed rotation replaced the previous committed value")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("notes", "TOKEN", "rotated"); err != nil {
		t.Fatal(err)
	}
	values, version, err = store.LoadCurrent("notes")
	if err != nil || version != 2 || values["TOKEN"] != "rotated" {
		t.Fatal("retry did not commit the complete rotated version")
	}
}
