package cli

import (
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
)

func TestArtifactJournalUsesSelectedDaemonOrFailsClosed(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root) // Keep Unix socket addresses within the platform's length limit.
	store, err := state.Open(filepath.Join("daemon", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &api.Server{Engine: kernel.New(store, kernel.Registry{}, "fixture"), Store: store,
		Authorize: func(*http.Request, *api.RunRequest) bool { return true }}
	for _, tc := range []struct {
		socket  string
		handler http.Handler
	}{
		{"current.sock", s.Handler()},
		{"old.sock", http.NotFoundHandler()},
	} {
		t.Run(tc.socket, func(t *testing.T) {
			listener, err := net.Listen("unix", tc.socket)
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: tc.handler}
			go server.Serve(listener)
			defer server.Close()
			a := &app{stateDir: filepath.Join(root, "upload"), socket: tc.socket}
			got, err := a.artifactJournal(t.Context())
			if tc.socket == "old.sock" {
				if err == nil || !strings.Contains(err.Error(), "404") {
					t.Fatalf("old daemon was accepted: %q, %v", got, err)
				}
			} else {
				want, resolveErr := filepath.EvalSymlinks(filepath.Join(root, store.Path()))
				if resolveErr != nil || err != nil || got != want {
					t.Fatalf("journal = %q, %v; want %q, %v", got, err, want, resolveErr)
				}
			}
			if _, err := os.Stat(a.stateDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("daemon upload created local state: %v", err)
			}
		})
	}
}

func TestArtifactJournalFallsBackFromStoppedUnixListener(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: "stopped.sock", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	a := &app{socket: "stopped.sock", stateDir: filepath.Join(dir, "local")}
	got, err := a.artifactJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(a.stateDir, "state.db"))
	if err != nil || got != want {
		t.Fatalf("stopped socket selected %q, want %q: %v", got, want, err)
	}
}

func TestArtifactJournalCreatesOnlyMissingLocalState(t *testing.T) {
	dir := t.TempDir()
	a := &app{stateDir: filepath.Join(dir, "fresh"), socket: filepath.Join(dir, "absent.sock")}
	path, err := a.artifactJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if version, err := state.InspectVersion(path); err != nil || version == nil || *version <= 0 {
		t.Fatalf("local journal was not initialized: %v %v", version, err)
	}

	// Version zero represents an existing historical SQLite journal.
	a.stateDir = dir
	oldPath := filepath.Join(dir, "state.db")
	db, err := sql.Open("sqlite", oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE fixture (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.artifactJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if version, err := state.InspectVersion(oldPath); err != nil || version == nil || *version != 0 {
		t.Fatalf("upload migrated the existing journal: %v %v", version, err)
	}
}
