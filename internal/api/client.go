package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"time"

	"github.com/kylebegeman/helios/internal/artifactcache"
	"github.com/kylebegeman/helios/internal/compat"
	"github.com/kylebegeman/helios/internal/kernel"
	"github.com/kylebegeman/helios/internal/state"
	"github.com/kylebegeman/helios/internal/version"
)

// Client talks to a daemon.
type Client struct {
	http *http.Client
	base string
}

// ErrDisconnected means the daemon went away while an operation streamed.
// The operation itself is journaled and finishes on the daemon's side.
var ErrDisconnected = errors.New("lost the connection to the daemon")

// Dial returns a client for the daemon's Unix socket. It doesn't connect
// until the first call.
func Dial(socket string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &Client{http: &http.Client{Transport: transport}, base: "http://bedrock"}
}

// NewClient returns a client for an HTTP base URL, for tests.
func NewClient(h *http.Client, base string) *Client { return &Client{http: h, base: base} }

// Reachable reports whether the daemon answers, within a short wait.
func (c *Client) Reachable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := c.Version(ctx)
	return err == nil
}

// Version implements Runner.
func (c *Client) Version(ctx context.Context) (version.Info, error) {
	var info version.Info
	err := c.getJSON(ctx, "/v1/version", &info)
	return info, err
}

// Capabilities describes the connected daemon's supported contracts.
func (c *Client) Capabilities(ctx context.Context) (compat.Info, error) {
	var info compat.Info
	err := c.getJSON(ctx, "/v1/capabilities", &info)
	return info, err
}

// ArtifactJournal returns the daemon's canonical journal path for a target upload.
func (c *Client) ArtifactJournal(ctx context.Context) (string, error) {
	var response artifactJournalResponse
	if err := c.getJSON(ctx, artifactJournalPath, &response); err != nil {
		return "", err
	}
	path := response.Journal
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != "state.db" {
		return "", errors.New("the daemon returned an invalid artifact journal path")
	}
	return path, nil
}

// List implements Runner.
func (c *Client) List(ctx context.Context, limit int) ([]Summary, error) {
	return c.ListFiltered(ctx, state.OperationFilter{Limit: limit})
}

// ListFiltered implements Runner. Filters use their own endpoint so an older
// daemon cannot ignore them and return unrelated history.
func (c *Client) ListFiltered(ctx context.Context, filter state.OperationFilter) ([]Summary, error) {
	query := url.Values{"limit": {strconv.Itoa(filter.Limit)}}
	path := "/v1/operations"
	if filter.Target != "" || filter.Kind != "" || filter.Failed || !filter.Since.IsZero() {
		path += "/history"
	}
	if filter.Target != "" {
		query.Set("app", filter.Target)
	}
	if filter.Kind != "" {
		query.Set("kind", filter.Kind)
	}
	if filter.Failed {
		query.Set("failed", "true")
	}
	if !filter.Since.IsZero() {
		query.Set("since", filter.Since.Format(time.RFC3339Nano))
	}
	var rows []Summary
	err := c.getJSON(ctx, path+"?"+query.Encode(), &rows)
	return rows, err
}

// Receipt implements Runner.
func (c *Client) Receipt(ctx context.Context, id string) (*kernel.Receipt, error) {
	var receipt kernel.Receipt
	if err := c.getJSON(ctx, "/v1/operations/"+url.PathEscape(id), &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// Output implements Runner. Saved output is returned only on this explicit
// request; ordinary receipts never acquire output fields.
func (c *Client) Output(ctx context.Context, id, step string) (*kernel.OperationOutput, error) {
	query := url.Values{}
	if step != "" {
		query.Set("step", step)
	}
	var output kernel.OperationOutput
	if err := c.getJSON(ctx, "/v1/operations/"+url.PathEscape(id)+"/output?"+query.Encode(), &output); err != nil {
		return nil, err
	}
	return &output, nil
}

// Plan implements Runner.
func (c *Client) Plan(ctx context.Context, kind string, input json.RawMessage) (*kernel.PlanView, error) {
	var view *kernel.PlanView
	err := c.stream(ctx, RunRequest{Kind: kind, Input: input, PlanOnly: true}, func(ev kernel.Event) {
		if ev.Type == kernel.EventPlanned {
			view = ev.Plan
		}
	})
	if err != nil {
		return nil, err
	}
	if view == nil {
		return nil, errors.New("the daemon sent no plan")
	}
	return view, nil
}

// Run implements Runner. The receipt comes from the stream's final event.
// When the daemon disappears mid-way the error is ErrDisconnected and the
// operation's ID is in the events already seen.
func (c *Client) Run(ctx context.Context, kind string, input json.RawMessage, emit func(kernel.Event)) (*kernel.Receipt, error) {
	return c.RunExpecting(ctx, kind, input, "", emit)
}

// RunExpecting implements Runner.
func (c *Client) RunExpecting(ctx context.Context, kind string, input json.RawMessage, expect string, emit func(kernel.Event)) (*kernel.Receipt, error) {
	var receipt *kernel.Receipt
	err := c.stream(ctx, RunRequest{Kind: kind, Input: input, Expect: expect}, func(ev kernel.Event) {
		if ev.Type == kernel.EventFinished {
			receipt = ev.Receipt
		}
		emit(ev)
	})
	if err != nil {
		return nil, err
	}
	if receipt == nil {
		return nil, ErrDisconnected
	}
	return receipt, nil
}

// Close implements Runner.
func (c *Client) Close() error {
	c.http.CloseIdleConnections()
	return nil
}

func (c *Client) getJSON(ctx context.Context, path string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apiError(resp)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

func (c *Client) stream(ctx context.Context, req RunRequest, each func(kernel.Event)) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	path := "/v1/operations"
	// Old daemons must reject managed inputs even if the socket changed
	// hands since the target registered the consuming journal.
	if len(artifactcache.Inputs(req.Kind, req.Input)) > 0 {
		path = managedOperationsPath
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apiError(resp)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		var envelope struct {
			kernel.Event
			Code       string `json:"code"`
			Retryable  bool   `json:"retryable"`
			APIVersion int    `json:"api_version"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &envelope); err != nil {
			return fmt.Errorf("bad event from the daemon: %w", err)
		}
		ev := envelope.Event
		if ev.Type == kernel.EventError {
			if envelope.Code != "" {
				return &Error{Message: ev.Message, Code: envelope.Code, Retryable: envelope.Retryable, APIVersion: envelope.APIVersion}
			}
			return errors.New(ev.Message)
		}
		each(ev)
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || ctx.Err() == nil {
			return fmt.Errorf("%w: %v", ErrDisconnected, err)
		}
		return err
	}
	return nil
}

func apiError(resp *http.Response) error {
	var body compat.Problem
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil && body.Error != "" {
		return &Error{Message: body.Error, Code: body.Code, Retryable: body.Retryable, APIVersion: body.APIVersion, Status: resp.StatusCode}
	}
	return &Error{Message: fmt.Sprintf("daemon answered %s", resp.Status), Code: "daemon_response", Status: resp.StatusCode}
}
