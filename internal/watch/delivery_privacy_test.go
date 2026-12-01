package watch

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/incident"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/state"
)

func TestDeliveryRedactsStoredAppDiagnosticsBeforePersonLegsReceiveThem(t *testing.T) {
	const oldValue = "fixture-prior-app-value"
	const currentValue = "fixture-current-app-value"
	const relayValue = "fixture-machine-value"
	requests := make(chan string, 1)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		requests <- string(data)
	}))
	defer endpoint.Close()
	sec := newSecrets(t)
	if _, err := sec.Set("site", "WORK_KEY", oldValue); err != nil {
		t.Fatal(err)
	}
	if _, err := sec.Set("site", "WORK_KEY", currentValue); err != nil {
		t.Fatal(err)
	}
	if _, _, err := integration.Set(sec, integration.NtfyName, map[string]string{"topic_url": endpoint.URL + "/fixture-alerts", "token": relayValue}); err != nil {
		t.Fatal(err)
	}
	w, now := newWatcher(t, nil)
	w.Notifier = &Alerts{Store: w.Store, Secrets: sec}
	if err := w.Store.RecordIntegrationUse(t.Context(), integration.EmailName, "alert: site "+oldValue, *now); err != nil {
		t.Fatal(err)
	}
	uses, err := w.Store.IntegrationUses(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(uses[integration.EmailName].Purpose, oldValue) {
		t.Error("an old alert delivery still displays its raw subject")
	}
	inc := state.Incident{Key: "app:site", Subject: "site " + relayValue, Severity: state.SeverityCritical, Message: "job failed " + oldValue + " " + currentValue, OpenedAt: *now}
	inc.ID, err = w.Store.OpenIncident(t.Context(), inc)
	if err != nil {
		t.Fatal(err)
	}
	inc.ResolvedAt, inc.NotifyError = now.Add(time.Minute), "retry"
	if err := w.Store.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	if err := w.Round(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	var received string
	select {
	case received = <-requests:
	default:
		t.Fatal("no recovery delivered")
	}
	if !strings.Contains(received, "job failed") {
		t.Fatal("lost the safe diagnostic")
	}
	for _, private := range []string{oldValue, currentValue, relayValue} {
		if strings.Contains(received, private) {
			t.Error("delivery included a private field")
		}
	}
	// The machine can still deliver this alert if an old app bundle is gone.
	if err := os.Remove(filepath.Join(sec.Dir, "site", "v1.age")); err != nil {
		t.Fatal(err)
	}
	a := &Alerts{Store: w.Store, Secrets: sec}
	if err := a.Notify(t.Context(), Notice{IncidentID: inc.ID, Key: inc.Key, Transition: TransitionResolved, Severity: inc.Severity, Subject: oldValue, Body: oldValue}); err != nil {
		t.Fatal(err)
	}
	select {
	case received = <-requests:
		if strings.Contains(received, oldValue) || !strings.Contains(received, "helios alerts show 1") {
			t.Error("unverified text must give way to an actionable generic alert")
		}
	default:
		t.Fatal("an unreadable old credential set silenced the page")
	}
}

func TestShortAppCredentialsNeverReachNotificationTextOrLoomEvidence(t *testing.T) {
	r := newLoomRig(t)
	if _, err := r.sec.Set("hello", "PIN", "x7"); err != nil {
		t.Fatal(err)
	}
	c := down("hello")
	c.Message = "fixture diagnostic PIN x7"
	r.rounds(3, c)
	req, _ := r.loom.last(t)
	if strings.Contains(string(req.body), "PIN x7") {
		t.Error("a short sealed credential reached the evidence payload")
	}
	subject, body, safe := incident.NoticeText(t.Context(), incident.Sources{Store: r.w.Store, Secrets: r.sec}, c.Key, c.Subject, c.Message)
	if safe && strings.Contains(subject+body, "x7") {
		t.Error("a short sealed credential reached person-facing text")
	}
}
