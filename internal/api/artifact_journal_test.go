package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/artifactcache"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
)

func TestManagedPlansAndRunsRequireAnOwnerAwareDaemon(t *testing.T) {
	old := http.NewServeMux()
	old.HandleFunc("POST /v1/operations", func(http.ResponseWriter, *http.Request) {
		t.Error("managed input reached the old operation endpoint")
	})
	srv := httptest.NewServer(old)
	defer srv.Close()
	client := NewClient(srv.Client(), srv.URL)
	path := filepath.Join(t.TempDir(), artifactcache.Directory, "binary-"+strings.Repeat("a", 64), "payload")
	input, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		t.Fatal(err)
	}
	_, planErr := client.Plan(t.Context(), "host.upgrade", input)
	_, runErr := client.Run(t.Context(), "host.upgrade", input, func(kernel.Event) {})
	for _, err := range []error{planErr, runErr} {
		var problem *Error
		if !errors.As(err, &problem) || problem.Status != http.StatusNotFound {
			t.Fatalf("expected old daemon to reject managed operation: %v", err)
		}
	}
}

func TestArtifactEndpointsRequireTheExistingReadAndRunAuthorizations(t *testing.T) {
	deny := &Server{Authorize: func(r *http.Request, req *RunRequest) bool {
		if r.Method == http.MethodPost && (req == nil || req.Kind != "host.upgrade") {
			t.Errorf("unexpected scoped request: %+v", req)
		}
		return false
	}}
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, artifactJournalPath, nil),
		httptest.NewRequest(http.MethodPost, managedOperationsPath, strings.NewReader(`{"kind":"host.upgrade"}`)),
	} {
		response := httptest.NewRecorder()
		deny.Handler().ServeHTTP(response, req)
		if response.Code != http.StatusForbidden {
			t.Errorf("%s got %d", req.URL, response.Code)
		}
	}
}

func TestRawAndManagedOperationRoutesCheckTheEngineJournal(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Server{Store: store, Engine: kernel.New(store, kernel.Registry{"host.upgrade": kernel.Exercise{}}, "daemon")}
	handler := fixtureHandler(s)
	path := filepath.Join(t.TempDir(), artifactcache.Directory, "binary-"+strings.Repeat("b", 64), "payload")
	for _, route := range []string{"/v1/operations", managedOperationsPath} {
		body, err := json.Marshal(map[string]any{
			"kind": "host.upgrade", "plan_only": true,
			"input": map[string]any{"path": path, "dir": t.TempDir(), "steps": 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, route, bytes.NewReader(body)))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "journal") {
			t.Fatalf("%s passed unregistered input to the planner: %d %s", route, response.Code, response.Body)
		}
	}
	if ops, err := store.List(t.Context(), 10); err != nil || len(ops) != 0 {
		t.Fatalf("admission changed the journal: %v %v", ops, err)
	}
}
