package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kylebegeman/helios/internal/api"
	"github.com/kylebegeman/helios/internal/gitdeploy"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
)

// One in-memory connection lets the HTTP server and its unread event stream
// run on the same virtual clock as shutdown.
type pipeListener struct {
	conns chan net.Conn
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	conn, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "test", Net: "pipe"} }
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.conns) })
	return nil
}

type streamingDefinition struct {
	writing chan struct{}
	wrote   chan struct{}
	finish  <-chan struct{}
}

func (*streamingDefinition) Kind() string { return "test.shutdown-stream" }
func (d *streamingDefinition) Plan(context.Context, json.RawMessage) (*kernel.Plan, error) {
	return &kernel.Plan{Target: "shutdown", Steps: []kernel.Step{{Name: "stream", Apply: func(ctx context.Context, out io.Writer) error {
		close(d.writing)
		fmt.Fprintln(out, "step output")
		close(d.wrote)
		<-d.finish
		return ctx.Err()
	}}}}, nil
}

func TestShutdownClosesAClientThatStopsReadingEvents(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("WATCHDOG_USEC", "")
	t.Setenv("WATCHDOG_PID", "")
	synctest.Test(t, func(t *testing.T) {
		store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		lifetime, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		def := &streamingDefinition{writing: make(chan struct{}), wrote: make(chan struct{}), finish: release}
		reg := kernel.Registry{}
		reg.Add(def)
		d := &daemon{store: store, cancel: cancel, logf: func(string, ...any) {},
			api: &api.Server{Store: store, Engine: kernel.New(store, reg, "test"), Lifetime: lifetime},
		}

		server, client := net.Pipe()
		listener := &pipeListener{conns: make(chan net.Conn, 1)}
		listener.conns <- server
		defer func() {
			cancel()
			client.Close()
			listener.Close()
			finish()
			if err := d.api.Drain(t.Context()); err != nil {
				t.Errorf("drain during cleanup: %v", err)
			}
		}()
		served := make(chan error, 1)
		// A pipe has no Unix peer credentials. Supply the role of this
		// synthetic operator while keeping the daemon's authorization policy.
		operator := context.WithValue(lifetime, socketRoleKey{}, socketOperator)
		go func() { served <- d.serveAPIListener(operator, &gitdeploy.Receiver{}, listener) }()

		body := fmt.Sprintf(`{"kind":%q,"input":null}`, def.Kind())
		if _, err := fmt.Fprintf(client, "POST /v1/operations HTTP/1.1\r\nHost: local\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatal(err)
		}
		events := json.NewDecoder(response.Body)
		for {
			var ev kernel.Event
			if err := events.Decode(&ev); err != nil {
				t.Fatal(err)
			}
			if ev.Type == kernel.EventStepStarted {
				break
			}
		}
		// The client stops reading after step_started. With an unbuffered
		// pipe its next event cannot be delivered.
		<-def.writing
		synctest.Wait()
		select {
		case <-def.wrote:
			t.Fatal("step output reached a client that stopped reading")
		default:
		}

		cancel()
		select {
		case err := <-served:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(7 * time.Second):
			t.Fatal("API did not stop within its shutdown grace")
		}
		// A stream deadline can release the handler's write. The client must
		// also see its connection closed before the operation finishes.
		client.SetReadDeadline(time.Now().Add(time.Second))
		if n, err := client.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Fatalf("client read after shutdown: %d bytes, %v; want EOF", n, err)
		}
		<-def.wrote
		drained := make(chan error, 1)
		go func() { drained <- d.api.Drain(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-drained:
			t.Fatalf("drain returned while the operation was still finishing: %v", err)
		default:
		}
		finish()
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
	})
}
