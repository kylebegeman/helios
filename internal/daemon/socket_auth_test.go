package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/state"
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
	op := api.RunRequest{Kind: app.DeployKind, Input: body}
	if !authorizePushDeploy(&op, dir) {
		t.Fatal("Git export should be allowed")
	}
	var bound app.DeployInput
	if err := json.Unmarshal(op.Input, &bound); err != nil || bound.ExpectedApp != "site" || bound.AllowElevated {
		t.Fatalf("wrong authority for legacy Git request: %+v, %v", bound, err)
	}
	push.ExpectedApp = "site"
	body, _ = json.Marshal(push)
	if !authorizePushDeploy(&api.RunRequest{Kind: app.DeployKind, Input: body}, dir) {
		t.Fatal("scoped Git export should be allowed")
	}
	push.AllowElevated = true
	body, _ = json.Marshal(push)
	if authorizePushDeploy(&api.RunRequest{Kind: app.DeployKind, Input: body}, dir) {
		t.Fatal("the Git service cannot approve host privileges")
	}
	push.AllowElevated = false
	push.ExpectedApp = "other"
	body, _ = json.Marshal(push)
	if authorizePushDeploy(&api.RunRequest{Kind: app.DeployKind, Input: body}, dir) {
		t.Fatal("the Git service cannot change the app scope of its export")
	}
	push.ExpectedApp = "site"
	push.Restore.Postgres = "fixture.dump"
	body, _ = json.Marshal(push)
	if authorizePushDeploy(&api.RunRequest{Kind: app.DeployKind, Input: body}, dir) {
		t.Fatal("a push must not choose restore inputs")
	}
	push.Restore = app.Restore{}
	push.SecretsFrom = "different"
	body, _ = json.Marshal(push)
	if authorizePushDeploy(&api.RunRequest{Kind: app.DeployKind, Input: body}, dir) {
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

func TestGitSocketRechecksMutableSourceAtPlanAndCapture(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "site", "export")
	if err := os.MkdirAll(src, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, extra string) {
		t.Helper()
		body := "app: " + name + "\nworkloads: {worker: {kind: worker, image: fixture" + extra + "}}\n"
		if err := os.WriteFile(filepath.Join(src, "helios.yaml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("site", "")
	raw, _ := json.Marshal(app.DeployInput{Source: src, Revision: "test"})
	op := api.RunRequest{Kind: app.DeployKind, Input: raw}
	if !authorizePushDeploy(&op, root) {
		t.Fatal("valid upload refused")
	}
	ctx := context.Background()
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	d := app.Deploy{Store: store, StateDir: dir}
	plan, err := d.Plan(ctx, op.Input)
	if err != nil {
		t.Fatal(err)
	}
	write("site", ", privileged: true")
	if _, err := d.Plan(ctx, op.Input); !errors.Is(err, app.ErrDeployNeedsOperator) {
		t.Fatalf("changed export accepted after socket admission: %v", err)
	}
	if err := plan.Steps[0].Apply(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "source changed") {
		t.Fatalf("changed export captured: %v", err)
	}
	write("other", "")
	if _, err := d.Plan(ctx, op.Input); err == nil || !strings.Contains(err.Error(), "expected app site") {
		t.Fatalf("upload changed app after admission: %v", err)
	}
}
