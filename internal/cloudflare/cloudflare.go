// Package cloudflare is the little of Cloudflare's API helios needs: find
// a zone, list, make, change and remove DNS records in it, and read the
// address ranges Cloudflare's proxy connects from.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kylebegeman/helios/internal/httpclient"
)

// DefaultBase is Cloudflare's API.
const DefaultBase = "https://api.cloudflare.com/client/v4"

const (
	responseLimit  = 4 << 20
	maxListPages   = 1000
	maxListBytes   = 64 << 20
	zonesPerPage   = 50
	recordsPerPage = 100
)

// Client talks to the API with one token.
type Client struct {
	Token string
	Base  string
	http  *http.Client
}

// New returns a client for a token.
func New(token string) *Client {
	return &Client{Token: token, Base: DefaultBase, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: httpclient.StopAtEndpoint}}
}

// Provider IDs occupy one path segment in subsequent mutation requests.
var validID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString

// Zone is a DNS zone the token can see.
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Record is one DNS record.
type Record struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// ErrNoZone means no zone the token can see holds a name.
var ErrNoZone = errors.New("no zone")

type envelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code int `json:"code"`
	} `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo *struct {
		Page       int  `json:"page"`
		TotalPages *int `json:"total_pages"`
		Count      *int `json:"count"`
		TotalCount *int `json:"total_count"`
	} `json:"result_info"`
}

// Both list endpoints can omit pagination metadata on a single-page response.
// Bound the combined result as well as each request before retaining the page.
type listing struct {
	bytes, rows, pages int
	total              *int
	ids                map[string]bool
}

func (l *listing) acceptID(id string) bool {
	if !validID(id) || l.ids[id] {
		return false
	}
	l.ids[id] = true
	return true
}

func (l *listing) more(env *envelope, page, count, perPage int) (bool, error) {
	l.bytes += len(env.Result)
	if l.bytes > maxListBytes || count > perPage {
		return false, errors.New("cloudflare listing exceeds the size limit")
	}
	if len(env.Result) == 0 || env.Result[0] != '[' {
		return false, errors.New("cloudflare listing is missing its result array")
	}
	l.rows += count
	info := env.ResultInfo
	if info == nil {
		if page == 1 && count < perPage {
			return false, nil
		}
		return false, errors.New("cloudflare listing is missing pagination information")
	}
	if (info.Count != nil && *info.Count != count) || (l.total != nil && info.TotalCount != nil && *l.total != *info.TotalCount) {
		return false, errors.New("cloudflare listing counts do not match")
	}
	if info.TotalCount != nil {
		l.total = info.TotalCount
	}
	if info.TotalPages == nil {
		complete := count < perPage
		if l.total != nil {
			complete = *l.total == l.rows
		}
		if page == 1 && info.Page >= 0 && info.Page <= 1 && complete {
			return false, nil
		}
		return false, errors.New("cloudflare listing is missing pagination information")
	}
	pages := *info.TotalPages
	if pages > maxListPages {
		return false, fmt.Errorf("cloudflare listing exceeds %d pages", maxListPages)
	}
	more := page < pages
	if l.total != nil && ((more && *l.total <= l.rows) || (!more && *l.total != l.rows)) {
		return false, errors.New("cloudflare listing is incomplete")
	}
	if pages == 0 && count == 0 && page == 1 && (info.Page == 1 || info.Page == 0) {
		return false, nil
	}
	if info.Page != page || pages < page || (more && count == 0) || (page > 1 && pages != l.pages) {
		return false, errors.New("cloudflare returned inconsistent pagination information")
	}
	l.pages = pages
	return more, nil
}

// An HTTP error may quote a malformed reply or Location header.
func requestError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New("cloudflare request failed")
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) (*envelope, error) {
	client := c.http
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: httpclient.StopAtEndpoint}
	}
	base := c.Base
	if base == "" {
		base = DefaultBase
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return nil, errors.New("invalid cloudflare request address")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, requestError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if err != nil {
		return nil, requestError(err)
	}
	if len(data) > responseLimit {
		return nil, fmt.Errorf("cloudflare answer exceeds %d bytes (HTTP %d)", responseLimit, resp.StatusCode)
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("cloudflare answered with invalid JSON (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !env.Success {
		if len(env.Errors) > 0 && env.Errors[0].Code != 0 {
			return nil, fmt.Errorf("cloudflare refused the request (HTTP %d, code %d)", resp.StatusCode, env.Errors[0].Code)
		}
		return nil, fmt.Errorf("cloudflare refused the request (HTTP %d)", resp.StatusCode)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return nil, fmt.Errorf("cloudflare answered with an invalid result (HTTP %d)", resp.StatusCode)
		}
	}
	return &env, nil
}

// Zones lists the zones the token can see.
func (c *Client) Zones(ctx context.Context) ([]Zone, error) {
	all := []Zone{}
	list := listing{ids: make(map[string]bool)}
	for page := 1; ; page++ {
		var zones []Zone
		env, err := c.do(ctx, http.MethodGet, "/zones?per_page="+strconv.Itoa(zonesPerPage)+"&page="+strconv.Itoa(page), nil, &zones)
		if err != nil {
			return nil, err
		}
		more, err := list.more(env, page, len(zones), zonesPerPage)
		if err != nil {
			return nil, err
		}
		for _, z := range zones {
			if !list.acceptID(z.ID) || strings.TrimSpace(z.Name) == "" {
				return nil, errors.New("cloudflare returned an invalid or repeated zone")
			}
		}
		all = append(all, zones...)
		if !more {
			return all, nil
		}
	}
}

// ZoneFor finds the zone that holds a host: the longest zone name the
// host ends with.
func (c *Client) ZoneFor(ctx context.Context, host string) (Zone, error) {
	zones, err := c.Zones(ctx)
	if err != nil {
		return Zone{}, err
	}
	return SelectZone(zones, host)
}

// SelectZone finds the most specific visible zone. A token can see the same
// DNS name in multiple accounts, so the selected name must have a single ID.
func SelectZone(zones []Zone, host string) (Zone, error) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	var best Zone
	var ambiguous bool
	for _, z := range zones {
		z.Name = strings.ToLower(strings.TrimSuffix(z.Name, "."))
		if host != z.Name && !strings.HasSuffix(host, "."+z.Name) {
			continue
		}
		if len(z.Name) > len(best.Name) {
			best, ambiguous = z, false
		} else if z.Name == best.Name && z.ID != best.ID {
			ambiguous = true
		}
	}
	if ambiguous {
		return Zone{}, errors.New("multiple visible zones match the DNS name; scope the token to the intended zone")
	}
	if best.ID == "" {
		return Zone{}, fmt.Errorf("%w for %s among %d zone(s) the token can see", ErrNoZone, host, len(zones))
	}
	return best, nil
}

// Records lists a zone's records, all of them when name is empty.
func (c *Client) Records(ctx context.Context, zoneID, name string) ([]Record, error) {
	var all []Record
	list := listing{ids: make(map[string]bool)}
	for page := 1; ; page++ {
		q := url.Values{"per_page": {strconv.Itoa(recordsPerPage)}, "page": {strconv.Itoa(page)}}
		if name != "" {
			q.Set("name", name)
		}
		var records []struct {
			Record
			ZoneID json.RawMessage `json:"zone_id"`
		}
		env, err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records?"+q.Encode(), nil, &records)
		if err != nil {
			return nil, err
		}
		more, err := list.more(env, page, len(records), recordsPerPage)
		if err != nil {
			return nil, err
		}
		for _, r := range records {
			// Some API versions omit zone_id. If supplied it must agree with
			// the endpoint, including for unfiltered zone-wide listings.
			if r.ZoneID != nil {
				var returnedID string
				if json.Unmarshal(r.ZoneID, &returnedID) != nil || returnedID != zoneID {
					return nil, errors.New("cloudflare returned a record outside the requested zone")
				}
			}
			if !list.acceptID(r.ID) || strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Type) == "" || (name != "" && !strings.EqualFold(r.Name, name)) {
				return nil, errors.New("cloudflare returned a record outside the requested scope")
			}
			all = append(all, r.Record)
		}
		if !more {
			return all, nil
		}
	}
}

// Create makes a record and returns it with its id.
func (c *Client) Create(ctx context.Context, zoneID string, r Record) (Record, error) {
	if r.TTL == 0 {
		r.TTL = 1 // automatic
	}
	var made Record
	_, err := c.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", r, &made)
	return made, err
}

// Update changes a record's content, proxied flag and comment.
func (c *Client) Update(ctx context.Context, zoneID string, r Record) error {
	body := map[string]any{"type": r.Type, "name": r.Name, "content": r.Content, "proxied": r.Proxied, "comment": r.Comment}
	if r.TTL != 0 {
		body["ttl"] = r.TTL
	}
	_, err := c.do(ctx, http.MethodPatch, "/zones/"+zoneID+"/dns_records/"+r.ID, body, nil)
	return err
}

// Delete removes a record.
func (c *Client) Delete(ctx context.Context, zoneID, recordID string) error {
	_, err := c.do(ctx, http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+recordID, nil, nil)
	return err
}

// Verify checks the token works by listing zones.
func (c *Client) Verify(ctx context.Context) ([]string, error) {
	zones, err := c.Zones(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(zones))
	for _, z := range zones {
		names = append(names, z.Name)
	}
	return names, nil
}

// Ranges are the addresses Cloudflare's proxy connects to an origin from.
type Ranges struct {
	IPv4 []string `json:"ipv4_cidrs"`
	IPv6 []string `json:"ipv6_cidrs"`
}

// All returns every range, IPv4 first.
func (r Ranges) All() []string {
	return append(append([]string(nil), r.IPv4...), r.IPv6...)
}

// RangesFile is where a machine keeps the ranges helios last read: host
// setup writes it, and the edge trusts what it lists to say who a visitor
// behind the proxy is.
const RangesFile = "/etc/bedrock/cloudflare-ranges.json"

// ParseRanges reads a kept list, refusing one that fails Check.
func ParseRanges(b []byte) (Ranges, error) {
	var r Ranges
	if err := json.Unmarshal(b, &r); err != nil {
		return Ranges{}, err
	}
	if err := r.Check(); err != nil {
		return Ranges{}, err
	}
	return r, nil
}

// Check refuses a list that would give far more than Cloudflare what is
// given to Cloudflare, whoever served it: something other than address
// ranges, or a range as wide as a continent. Cloudflare's are /12 to /22
// and /29 to /32.
func (r Ranges) Check() error {
	if len(r.IPv4) == 0 {
		return errors.New("the list has no IPv4 ranges")
	}
	for _, list := range []struct {
		ranges []string
		v4     bool
		widest int
	}{{r.IPv4, true, 8}, {r.IPv6, false, 16}} {
		for _, s := range list.ranges {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return fmt.Errorf("%q is not an address range", s)
			}
			if p.Addr().Is4() != list.v4 || p != p.Masked() || p.Bits() < list.widest {
				return fmt.Errorf("%q is not a range helios will trust as Cloudflare's", s)
			}
		}
	}
	return nil
}

// IPs reads Cloudflare's published ranges. The list is public: it needs
// no token, so a client made with New("") can ask.
func (c *Client) IPs(ctx context.Context) (Ranges, error) {
	var r Ranges
	if _, err := c.do(ctx, http.MethodGet, "/ips", nil, &r); err != nil {
		return Ranges{}, err
	}
	if err := r.Check(); err != nil {
		return Ranges{}, errors.New("cloudflare returned an invalid address range list")
	}
	return r, nil
}
