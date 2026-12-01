package restic

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/docker"
	"github.com/kylebegeman/helios/internal/docker/dockertest"
)

func resticFaultServer(t *testing.T, fault func(http.ResponseWriter, *http.Request) bool) *dockertest.Server {
	t.Helper()
	fake := dockertest.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fault(w, r) {
			fake.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp"+strings.TrimPrefix(server.URL, "http"))
	return fake
}

func TestResticRemovesItsHelperAfterAStartFailure(t *testing.T) {
	fake := resticFaultServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/start") {
			http.Error(w, `{"message":"cannot start"}`, http.StatusInternalServerError)
			return true
		}
		return false
	})
	var name string
	fake.OnCreate = func(c dockertest.Container) { name = c.Name }
	if _, err := runner(t).run(context.Background(), nil, "snapshots"); err == nil {
		t.Fatal("start failure was lost")
	}
	if _, exists := fake.Container(name); exists {
		t.Fatal("failed helper leaked")
	}
}

func TestResticReportsRemovalFailureEvenForAnExistingRepository(t *testing.T) {
	fake := resticFaultServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			http.Error(w, `{"message":"removal unavailable"}`, http.StatusInternalServerError)
			return true
		}
		return false
	})
	fake.OnCreate = func(c dockertest.Container) {
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter = 1
			c.ExitCode = 1
			c.Logs = "repository already initialized"
		})
	}
	if _, err := runner(t).Ensure(context.Background()); err == nil || !strings.Contains(err.Error(), "removal unavailable") {
		t.Fatalf("lost helper cleanup failure: %v", err)
	}
}

func TestResticRejectsMalformedShellAssignments(t *testing.T) {
	for _, pair := range []string{"NO_VALUE", "BAD-NAME=value", "A;echo injected=value", "1NAME=value", "=value", "NAME=has\x00nul"} {
		if dir, err := secretsFile([]string{pair}); err == nil {
			os.RemoveAll(dir)
			t.Errorf("accepted malformed assignment %q", pair)
		}
	}
}

func TestRepositoryCredentialsStayOutOfHelperDiagnostics(t *testing.T) {
	fake := dockertest.New(t)
	r := runner(t)
	const fixture = "fixture-repository-credential"
	r.Repo.Password = fixture
	fake.OnCreate = func(c dockertest.Container) {
		fake.Update(c.Name, func(c *dockertest.Container) {
			c.ExitAfter, c.ExitCode = 1, 1
			c.Logs = "repository rejected " + fixture
		})
	}
	var log strings.Builder
	r.Log = func(line string) { log.WriteString(line) }
	_, err := r.Ensure(context.Background())
	if err == nil || strings.Contains(err.Error()+log.String(), fixture) {
		t.Fatal("repository diagnostic must report failure without the credential")
	}
}

func TestRecoveryRemovesOnlyTheStoppedHelpersCredentialFile(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	credentials, err := secretsFile([]string{"RESTIC_PASSWORD=fixture"})
	if err != nil {
		t.Fatal(err)
	}
	staging := t.TempDir()
	name := "bedrock-test-restic-" + strings.TrimPrefix(filepath.Base(credentials), "bedrock-restic-")
	fake := dockertest.New(t)
	fake.Add(dockertest.Container{Name: name, Labels: map[string]string{docker.LabelOwner: docker.OwnerValue, docker.LabelApp: "test", docker.LabelWorkload: "backup"}, HostConfig: dockertest.HostConfig{Binds: []string{DirMount(staging, true), credentials + ":" + secretsInside + ":ro"}}})
	other, err := secretsFile([]string{"RESTIC_PASSWORD=another-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if err := StopHelpersReading(context.Background(), runner(t).Engine, "test", staging); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(credentials); !os.IsNotExist(err) {
		t.Fatal("stopped helper's credentials remain")
	}
	if _, err := os.Stat(filepath.Join(other, "env")); err != nil {
		t.Fatal("unrelated credentials changed")
	}
}
