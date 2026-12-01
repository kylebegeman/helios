package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/app"
)

func TestSocketRolesAndGitRequestScope(t *testing.T) {
	req := httptest.NewRequest("GET", "/v1/version", nil)
	git := req.WithContext(context.WithValue(req.Context(), socketRoleKey{}, socketGit))
	if authorizeSocket(req, nil) || !authorizeSocket(git, nil) || authorizeSocket(git, &api.RunRequest{Kind: "fixture.operation"}) {
		t.Fatal("socket role grants differ from the service contract")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "site", "tree")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "helios.yaml"), []byte("app: site\nworkloads: {worker: {kind: worker, image: fixture}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	push := app.DeployInput{Source: src, Revision: "fixture"}
	body, _ := json.Marshal(push)
	if !allowedPushSource(body, dir) {
		t.Fatal("Git export should be allowed")
	}
	push.Restore.Postgres = "fixture.dump"
	body, _ = json.Marshal(push)
	if allowedPushSource(body, dir) {
		t.Fatal("a push must not choose restore inputs")
	}
	push.Restore = app.Restore{}
	push.SecretsFrom = "different"
	body, _ = json.Marshal(push)
	if allowedPushSource(body, dir) {
		t.Fatal("only Git export fields belong in the request")
	}
}

func TestSocketIdentifiesLocalOperator(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "api.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	client, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if role := socketCaller(context.Background(), conn).Value(socketRoleKey{}); role != socketOperator {
		t.Fatal("local Unix peer UID was not identified")
	}
}
