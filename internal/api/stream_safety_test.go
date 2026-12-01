package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
)

// The response body writes to an unbuffered connection. Its peer never
// reads, so the first event blocks until the handler's write deadline.
type nonreadingEventResponse struct {
	http.ResponseWriter
	net.Conn
	writeErr error
}

func (w *nonreadingEventResponse) Write(p []byte) (int, error) {
	n, err := w.Conn.Write(p)
	w.writeErr = err
	return n, err
}

func TestNonreadingEventClientCannotBlockAnOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		reg := kernel.Registry{}
		reg.Add(kernel.Exercise{})
		api := &Server{Store: store, Engine: kernel.New(store, reg, "test")}
		body, err := json.Marshal(RunRequest{Kind: kernel.ExerciseKind, Input: input(t, t.TempDir(), 1, 0)})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/operations", bytes.NewReader(body))

		writer, reader := net.Pipe()
		defer writer.Close()
		defer reader.Close()
		resp := &nonreadingEventResponse{ResponseWriter: httptest.NewRecorder(), Conn: writer}
		// Release a regressed handler that never times out. Closing the peer
		// produces a different error from a deadline on the blocked write.
		guard := time.AfterFunc(10*time.Second, func() { reader.Close() })
		defer guard.Stop()
		fixtureHandler(api).ServeHTTP(resp, req)
		if !errors.Is(resp.writeErr, os.ErrDeadlineExceeded) {
			t.Fatalf("blocked event write ended with %v, want a write deadline", resp.writeErr)
		}

		if err := api.Drain(t.Context()); err != nil {
			t.Fatal(err)
		}
		operations, err := store.List(t.Context(), 1)
		if err != nil || len(operations) != 1 || operations[0].Status != state.Succeeded {
			t.Fatalf("stream failure prevented successful operation: %+v, %v", operations, err)
		}
	})
}
