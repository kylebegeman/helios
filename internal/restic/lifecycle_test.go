package restic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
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

func TestFailedBackupNeverTakesTheLogsOrContainerOfAnotherOwner(t *testing.T) {
	for _, label := range []string{docker.LabelOwner, docker.LabelApp, docker.LabelWorkload} {
		t.Run(label, func(t *testing.T) {
			var name string
			var fake *dockertest.Server
			fake = resticFaultServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/start") {
					return false
				}
				// The name now resolves to a different container. All but one
				// label still match, as on a similarly named app or workload.
				fake.Update(name, func(c *dockertest.Container) { c.Labels[label] += "-archive" })
				http.Error(w, `{"message":"could not start helper"}`, http.StatusConflict)
				return true
			})
			fake.OnCreate = func(c dockertest.Container) { name = c.Name }
			if _, err := runner(t).Backup(context.Background(), "site", nil, DataRoot); err == nil {
				t.Fatal("failed helper start counted as a backup")
			}
			if _, exists := fake.Container(name); !exists {
				t.Fatal("cleanup removed the foreign container")
			}
			for _, call := range fake.Calls() {
				if strings.HasSuffix(call, "/logs") || strings.HasSuffix(call, "/stop") || strings.HasPrefix(call, "DELETE ") {
					t.Fatalf("cleanup touched the foreign container: %s", call)
				}
			}
		})
	}
}

func TestInterruptedBackupAndPruneReturnTheCallersCancellation(t *testing.T) {
	for _, action := range []string{"backup", "prune"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(safetyContext(t))
			defer cancel()
			var fake *dockertest.Server
			fake = resticFaultServer(t, func(_ http.ResponseWriter, req *http.Request) bool {
				// Wait until Docker has started the helper. An interruption at
				// this point must win even if its output looks successful.
				if prefix, ok := strings.CutSuffix(req.URL.Path, "/json"); ok {
					if c, ok := fake.Container(path.Base(prefix)); ok && c.Running {
						cancel()
					}
				}
				return false
			})
			fake.OnCreate = func(c dockertest.Container) {
				fake.Update(c.Name, func(c *dockertest.Container) {
					c.Logs = `{"message_type":"summary","snapshot_id":"unfinished"}`
				})
			}
			r := runner(t)
			var err error
			if action == "backup" {
				var got *Summary
				got, err = r.Backup(ctx, "site", nil, DataRoot)
				if got != nil {
					t.Fatalf("interrupted backup returned a snapshot: %+v", got)
				}
			} else {
				err = r.Prune(ctx, false)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted %s: %v", action, err)
			}
			stop := fake.Last(func(c string) bool { return strings.HasSuffix(c, "/stop") })
			remove := fake.Last(func(c string) bool { return strings.HasPrefix(c, "DELETE /containers/") })
			if stop < 0 || remove <= stop {
				t.Fatalf("interrupted %s helper was not stopped and removed: %v", action, fake.Calls())
			}
		})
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
