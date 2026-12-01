package edge

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
)

func TestEdgeEnsureRefusesForeignContainersAndInspectionOutagesBeforeMutation(t *testing.T) {
	for _, outage := range []bool{false, true} {
		t.Run(map[bool]string{false: "foreign container", true: "inspection outage"}[outage], func(t *testing.T) {
			fake := dockertest.New(t)
			fake.Add(dockertest.Container{Name: Container, Running: true})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if outage && strings.HasSuffix(r.URL.Path, "/containers/"+Container+"/json") {
					http.Error(w, `{"message":"inspection unavailable"}`, http.StatusServiceUnavailable)
					return
				}
				fake.ServeHTTP(w, r)
			}))
			defer server.Close()
			t.Setenv("DOCKER_HOST", "tcp"+strings.TrimPrefix(server.URL, "http"))
			e, err := docker.Connect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if err := Ensure(context.Background(), e, nil, io.Discard); err == nil {
				t.Fatal("claimed the edge despite an ownership or inspection failure")
			}
			for _, call := range fake.Calls() {
				if strings.HasPrefix(call, "POST ") || strings.HasPrefix(call, "DELETE ") {
					t.Fatalf("mutated Docker before edge preflight: %v", fake.Calls())
				}
			}
		})
	}
}

func TestRestartConfigIsPrivateInAnExistingBootDirectory(t *testing.T) {
	previous := syscall.Umask(0022)
	defer syscall.Umask(previous)
	dir := t.TempDir()
	path := filepath.Join(dir, "caddy.json")
	if err := os.WriteFile(path, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteBoot(path, Initial()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("boot configuration mode = %o", info.Mode().Perm())
	}
}
