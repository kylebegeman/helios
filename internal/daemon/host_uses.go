package daemon

import (
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/kylebegeman/helios/internal/app"
	"github.com/kylebegeman/helios/internal/integration"
	"github.com/kylebegeman/helios/internal/peer"
	"github.com/kylebegeman/helios/internal/secrets"
)

// hostUses lists what Helios on this machine reaches at a public host that one
// of the machine's own apps can be serving, for a removal to say when it takes
// that app away. The Core that answers the sign-in is left out, because
// app.Remove refuses to take it from under another app. What couldn't be read
// comes back as the error, beside everything that could. Only hosts and paths
// leave here: a topic's URL and a task's are credentials.
func hostUses(sec *secrets.Store) ([]app.HostUse, error) {
	var uses []app.HostUse
	var unread []error
	read := func(err error) bool {
		if err != nil && !errors.Is(err, integration.ErrNotSet) && !errors.Is(err, peer.ErrNotSet) {
			unread = append(unread, err)
		}
		return err == nil
	}
	if st, err := integration.LoadStorage(sec); read(err) && st.Endpoint != "" {
		uses = append(uses, app.HostUse{At: []app.HostPath{hostPath(st.Endpoint)},
			Stops: "nothing is backed up", Until: "helios integration set storage names another store"})
	}
	if topic, err := integration.LoadNtfy(sec); read(err) {
		uses = append(uses, app.HostUse{At: []app.HostPath{hostPath(topic.Server)},
			Stops: "no alert reaches a phone through ntfy", Until: "helios integration set ntfy names another topic"})
	}
	if relays, err := integration.LoadEmailRelays(sec); read(err) {
		for _, relay := range relays {
			// Past the edge, whatever the port: that one speaks only HTTP.
			uses = append(uses, app.HostUse{At: []app.HostPath{{Host: strings.ToLower(relay.Host), Port: relay.Port}},
				Stops: "no alert goes out through that mail server", Until: "helios integration set " + relay.Name + " names another one"})
		}
	}
	if hook, err := integration.LoadLoomWebhook(sec); read(err) {
		at := hostPath(hook.URL)
		at.Path = "/v1/hooks/" // the rest of it is the task's, token and all
		uses = append(uses, app.HostUse{At: []app.HostPath{at},
			Stops: "no critical incident opens a Loom thread", Until: "helios integration set loom_webhook names another task"})
	}
	if c, err := peer.Load(sec); read(err) && len(c.Self.Public) > 0 {
		use := app.HostUse{Stops: "this machine fails its own check and can hold back the alert for a dead peer",
			Until: "helios peer init, given --name and --listen as they are, names another --public URL"}
		for _, public := range c.Self.Public {
			use.At = append(use.At, hostPath(public))
		}
		uses = append(uses, use)
	}
	return uses, errors.Join(unread...)
}

// hostPath is where a stored URL leads. The edge serves the web's own ports, and
// one with another has an app that publishes it.
func hostPath(raw string) app.HostPath {
	u, err := url.Parse(raw)
	if err != nil {
		return app.HostPath{}
	}
	at := app.HostPath{Host: strings.ToLower(u.Hostname()), Path: u.Path}
	if at.Path == "" {
		at.Path = "/"
	}
	if port, err := strconv.Atoi(u.Port()); err == nil && port != 80 && port != 443 {
		at.Port = port
	}
	return at
}
