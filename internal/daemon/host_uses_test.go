package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/edge"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/peer"
	"github.com/kylebegeman/helios/internal/secrets"
	"github.com/kylebegeman/helios/internal/state"
)

// Helios reaches some of what it needs at a public host, and an app beside it
// can be what answers there: the bucket's store, the server alerts go through,
// the page this machine checks itself by. Taking that app away is allowed, and
// whoever approves it is told what stops and how to change it.
func TestARemovalSaysWhatHeliosItselfLoses(t *testing.T) {
	ctx := context.Background()
	// A removal asks where a host leads before it says what is lost there, and
	// nothing leaves this machine for it.
	public := edge.PublicResolver
	edge.PublicResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no DNS in this test")
	}}
	t.Cleanup(func() { edge.PublicResolver = public })
	stateDir := t.TempDir()
	store, err := state.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sec := &secrets.Store{Dir: filepath.Join(stateDir, "secrets"), KeyPath: filepath.Join(stateDir, "key")}
	if _, _, _, err := sec.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	const token = "a-token-that-is-nobodys-business"
	for name, values := range map[string]map[string]string{
		integration.StorageName:     {"kind": "s3", "endpoint": "https://store.example.com", "key_id": "id", "key": "k", "bucket_prefix": "helios"},
		integration.NtfyName:        {"topic_url": "https://push.example.com/" + token},
		integration.EmailName:       {"smtp_host": "mail.example.com", "from": "helios@example.com", "to": "you@example.com"},
		integration.Email2Name:      {"smtp_host": "smtp.example.net", "from": "helios@example.com", "to": "you@example.com"},
		integration.LoomWebhookName: {"url": "https://relay.example.com/v1/hooks/0123456789abcdef/task/" + token, "secret": strings.Repeat("s", 32)},
	} {
		if _, _, err := integration.Set(sec, name, values); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := peer.Update(sec, true, func(c *peer.Config) error {
		c.Self = peer.Self{Name: "web1", Listen: "127.0.0.1:7700", Public: []string{"https://status.example.com/health"}}
		c.Token, err = peer.NewToken()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	routing := func(host string) string {
		return `"web":{"kind":"web","image":"x","port":80,"routes":[{"host":"` + host + `"}]}`
	}
	// A mail server has a port of its own, past the edge. Whoever serves its name
	// on the web is somebody else.
	for name, workload := range map[string]string{"store": routing("store.example.com"), "push": routing("push.example.com"), "webmail": routing("mail.example.com"),
		"post": `"smtp":{"kind":"worker","image":"x","singleton":true,"ports":[{"port":587}]}`, "relay": routing("relay.example.com"), "status": routing("status.example.com"), "blog": routing("blog.example.com")} {
		m := json.RawMessage(`{"app":"` + name + `","workloads":{` + workload + `}}`)
		if err := store.SaveRevision(ctx, state.Revision{App: name, ID: "r1", Status: state.RevisionActive, Manifest: m, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	engine := kernel.New(store, Registry(store, sec, "", stateDir), "test")
	for name, want := range map[string]string{
		"store":   "only store answers what helios asks at store.example.com, so without it nothing is backed up until helios integration set storage names another store",
		"push":    "only push answers what helios asks at push.example.com, so without it no alert reaches a phone through ntfy until helios integration set ntfy names another topic",
		"post":    "only post answers what helios asks at mail.example.com:587, so without it no alert goes out through that mail server until helios integration set email names another one",
		"relay":   "only relay answers what helios asks at relay.example.com, so without it no critical incident opens a Loom thread until helios integration set loom_webhook names another task",
		"status":  "only status answers what helios asks at status.example.com, so without it this machine fails its own check and can hold back the alert for a dead peer until helios peer init, given --name and --listen as they are, names another --public URL",
		"webmail": "",
		"blog":    "",
	} {
		view, err := engine.PlanOnly(ctx, app.RemoveKind, json.RawMessage(`{"app":"`+name+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		if step := view.Steps[0]; step.Name != "unroute" || step.Note != want {
			t.Errorf("%s: the %s step notes %q\nwant %q", name, step.Name, step.Note, want)
		}
		if text, _ := json.Marshal(view); strings.Contains(string(text), token) {
			t.Errorf("%s: the plan shows a credential: %s", name, text)
		}
	}
	// One value that can't be read hides nothing about the others.
	damaged := "not a URL with " + token
	if _, err := sec.SetAll(integration.App, map[string]*string{"NTFY_TOPIC_URL": &damaged}); err != nil {
		t.Fatal(err)
	}
	uses, err := hostUses(sec)
	if len(uses) != 5 || err == nil || !strings.Contains(err.Error(), "ntfy.topic_url") || strings.Contains(err.Error(), token) {
		t.Errorf("with a damaged topic: %d uses, %v", len(uses), err)
	}
}
