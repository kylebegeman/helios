package cli

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/incident"
	"github.com/kylebegeman/helios/internal/state"
)

func TestWatchRejectsPrivateURLComponentsAndLetsAnOperatorRemoveOldRegistrations(t *testing.T) {
	dir := t.TempDir()
	const marker = "fixture-watch-field"
	const legacy = "https://example.com/health?version=" + marker
	for _, raw := range []string{legacy, "https://" + marker + "@example.com/ok", "https://example.com/ok#" + marker, "https:///" + marker, "https://example.com:65536/" + marker, "https://example.com/" + marker + "%zz"} {
		out, msg, code := run(t, dir, "watch", "add", raw)
		if code == 0 || strings.Contains(out+msg, marker) {
			t.Error("an invalid registration was accepted or echoed")
		}
	}
	store, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db, err := sql.Open("sqlite", store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec("INSERT OR REPLACE INTO watches (url, added_at) VALUES (?, 0)", legacy)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	inc := state.Incident{Key: "watch:" + legacy, Subject: legacy, Message: marker, Severity: state.SeverityCritical, OpenedAt: now}
	inc.ID, err = store.OpenIncident(t.Context(), inc)
	if err != nil {
		t.Fatal(err)
	}
	e := &incident.Evidence{Schema: incident.Schema, Incident: incident.Incident{ID: inc.ID, Key: inc.Key, Subject: inc.Subject, Message: marker, OpenedAt: now}, History: &incident.History{Incidents: []incident.PriorIncident{{Message: marker}}}}
	if err := incident.Save(dir, e); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"watch"}, {"alerts"}, {"--json", "alerts", "show", "1", "--evidence"}, {"alerts", "review", "1"}} {
		out, msg, code := run(t, dir, args...)
		if code != 0 || strings.Contains(out+msg, marker) {
			t.Errorf("%v displayed a private field or failed", args)
		}
	}
	out, msg, code := run(t, dir, "--json", "watch")
	var watches []struct {
		URL      string
		Disabled bool
	}
	if code != 0 || strings.Contains(out+msg, marker) || json.Unmarshal([]byte(out), &watches) != nil || len(watches) != 1 || !watches[0].Disabled {
		t.Fatal("legacy watch needs a safe removal identifier")
	}
	for _, raw := range []string{watches[0].URL, legacy} {
		out, msg, code := run(t, dir, "watch", "remove", raw)
		if strings.Contains(out+msg, marker) || (code == 0) != (raw == watches[0].URL) {
			t.Fatal("removal did not use the identifier safely")
		}
	}
}
