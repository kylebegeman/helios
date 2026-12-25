package dns

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/cloudflare"
	"github.com/kylebegeman/helios/internal/cloudflare/cloudflaretest"
	"github.com/kylebegeman/helios/internal/manifest"
)

const here = "203.0.113.10"

func setup(t *testing.T) (*Manager, *cloudflaretest.Server) {
	t.Helper()
	fake := cloudflaretest.New("t0ken", "home.example", "example.com")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cf := cloudflare.New("t0ken")
	cf.Base = srv.URL + "/client/v4"
	return &Manager{CF: cf, Hostname: "bedrock-lane", Addresses: []string{here, "2001:db8::1"}}, fake
}

func TestRecordsAreMadeKeptUpdatedAndRemoved(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	out, err := m.Ensure(ctx, "almanac", "api.lane.home.example", manifest.DNSDirect, false)
	if err != nil || out.Action != "made" {
		t.Fatalf("%+v %v", out, err)
	}
	recs := fake.Records()
	if len(recs) != 1 || recs[0].Content != here || recs[0].Proxied || recs[0].Comment != "bedrock: almanac on bedrock-lane" || recs[0].Type != "A" {
		t.Fatalf("%+v", recs)
	}
	if out, _ := m.Ensure(ctx, "almanac", "api.lane.home.example", manifest.DNSDirect, false); out.Action != "kept" {
		t.Fatalf("second ensure: %+v", out)
	}
	if out, _ := m.Ensure(ctx, "almanac", "api.lane.home.example", manifest.DNSProxied, false); out.Action != "updated" || !fake.Records()[0].Proxied {
		t.Fatalf("to proxied: %+v %+v", out, fake.Records())
	}
	// Someone's hand-made record for another host stays untouched.
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "www.home.example", Content: "203.0.113.9"})
	removed, _, err := m.Remove(ctx, "almanac", []string{"api.lane.home.example", "www.home.example"}, nil)
	if err != nil || strings.Join(removed, ",") != "api.lane.home.example" {
		t.Fatalf("removed %v %v", removed, err)
	}
	if recs := fake.Records(); len(recs) != 1 || recs[0].Name != "www.home.example" {
		t.Fatalf("left: %+v", recs)
	}
}

func TestARecordElsewhereIsNeverTakenSilently(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "storywriter.home.example", Content: "198.51.100.20", Comment: "bedrock: story-writer on second-host"})
	_, err := m.Ensure(ctx, "story-writer", "storywriter.home.example", manifest.DNSDirect, false)
	if !errors.Is(err, ErrElsewhere) || !strings.Contains(err.Error(), "198.51.100.20 (story-writer on second-host)") || !strings.Contains(err.Error(), "helios dns point storywriter.home.example") {
		t.Fatalf("%v", err)
	}
	// The other machine's record must not be removed by this machine.
	if removed, _, _ := m.Remove(ctx, "story-writer", []string{"storywriter.home.example"}, nil); len(removed) != 0 {
		t.Fatal("removed another machine's record")
	}
	out, err := m.Ensure(ctx, "story-writer", "storywriter.home.example", manifest.DNSDirect, true)
	if err != nil || out.Action != "updated" {
		t.Fatalf("point: %+v %v", out, err)
	}
	if r := fake.Records()[0]; r.Content != here || r.Comment != "bedrock: story-writer on bedrock-lane" {
		t.Fatalf("%+v", r)
	}
}

func TestACNAMEBlocksUntilPointed(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	fake.Seed(cloudflaretest.Record{Type: "CNAME", Name: "go.home.example", Content: "old.example.net"})
	if _, err := m.Ensure(ctx, "almanac", "go.home.example", manifest.DNSDirect, false); err == nil || !strings.Contains(err.Error(), "CNAME") {
		t.Fatalf("%v", err)
	}
	if out, err := m.Ensure(ctx, "almanac", "go.home.example", manifest.DNSDirect, true); err != nil || out.Action != "made" {
		t.Fatalf("%+v %v", out, err)
	}
	if recs := fake.Records(); len(recs) != 1 || recs[0].Type != "A" {
		t.Fatalf("%+v", recs)
	}
}

func TestLookAndAudit(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	if _, err := m.Ensure(ctx, "almanac", "api.lane.home.example", manifest.DNSDirect, false); err != nil {
		t.Fatal(err)
	}
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "*.lane.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "old.lane.home.example", Content: here, Comment: "bedrock: gone on bedrock-lane"})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "hello.lane.home.example", Content: "198.51.100.7"})
	routes := []Route{
		{App: "almanac", Host: "api.lane.home.example", Mode: manifest.DNSDirect},
		{App: "hello", Host: "hello.lane.home.example"},
		{App: "site", Host: "site.lane.home.example"},
		{App: "shop", Host: "shop.nowhere.test"},
	}
	statuses, err := m.Look(ctx, routes)
	if err != nil {
		t.Fatal(err)
	}
	verdicts := map[string]string{}
	for _, s := range statuses {
		verdicts[s.Host] = s.Verdict
	}
	if verdicts["api.lane.home.example"] != "ok" || verdicts["hello.lane.home.example"] != "points elsewhere" || verdicts["site.lane.home.example"] != "covered by *.lane.home.example, which points here" || verdicts["shop.nowhere.test"] != "not in a zone this token sees" {
		t.Fatalf("%v", verdicts)
	}
	findings, err := m.Audit(ctx, routes)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, f := range findings {
		lines = append(lines, f.Host+": "+f.What)
		// Only a record pointing here with no route is one to drop.
		if want := f.Host == "home.example" || f.Host == "old.lane.home.example"; f.Droppable != want {
			t.Errorf("%s droppable %v, want %v", f.Host, f.Droppable, want)
		}
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"home.example: points at this machine without a route: nothing answers for it",
		"old.lane.home.example: made by helios for gone on bedrock-lane, which no longer routes it",
		"hello.lane.home.example: routed by hello here but points at 198.51.100.7",
		"shop.nowhere.test: routed by shop but in no zone this token sees",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("audit lacks %q:\n%s", want, joined)
		}
	}
	for _, not := range []string{"*.lane.home.example", "api.lane.home.example:", "site.lane.home.example"} {
		if strings.Contains(joined, not) {
			t.Errorf("audit shouldn't mention %q:\n%s", not, joined)
		}
	}
}

func TestDepthBelowTheZone(t *testing.T) {
	for host, want := range map[string]int{"api.home.example": 1, "api.lane.home.example": 2, "home.example": 0} {
		if got := (Outcome{Host: host, Zone: "home.example"}).Depth(); got != want {
			t.Errorf("%s: depth %d, want %d", host, got, want)
		}
	}
}

func TestARecordPointedElsewhereByHandStaysWhenTheAppLeaves(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	// helios's own comment is still on it, but someone moved it since.
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "site.home.example", Content: "203.0.113.9", Comment: "bedrock: site on bedrock-lane"})
	removed, _, err := m.Remove(ctx, "site", []string{"site.home.example"}, nil)
	if err != nil || len(removed) != 0 {
		t.Fatalf("removed %v %v", removed, err)
	}
	if recs := fake.Records(); len(recs) != 1 {
		t.Fatalf("the moved record went: %+v", recs)
	}
}

func TestPointingSaysWhatItTookOutOfTheWay(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	fake.Seed(cloudflaretest.Record{Type: "CNAME", Name: "www.home.example", Content: "home.example"})
	out, err := m.Ensure(ctx, "site", "www.home.example", manifest.DNSDirect, true)
	if err != nil || out.Action != "made" || strings.Join(out.Removed, ",") != "CNAME home.example" {
		t.Fatalf("%+v %v", out, err)
	}
	if !strings.Contains(out.String(), "removed CNAME home.example") {
		t.Fatalf("the outcome doesn't say: %s", out)
	}
}

func TestADropTakesOnlyRecordsThatPointHereAtExactlyThatName(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "loom.home.example", Content: here, Comment: "bedrock: loom on bedrock-lane"})
	fake.Seed(cloudflaretest.Record{Type: "AAAA", Name: "loom.home.example", Content: "2001:db8::1"})
	fake.Seed(cloudflaretest.Record{Type: "TXT", Name: "loom.home.example", Content: "v=spf1 -all"})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "*.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "mixed.home.example", Content: here})
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "mixed.home.example", Content: "198.51.100.20"})
	// helios's comment naming this machine, but pointed elsewhere since:
	// where it points decides, not what it says.
	fake.Seed(cloudflaretest.Record{Type: "A", Name: "moved.home.example", Content: "198.51.100.20", Comment: "bedrock: moved on bedrock-lane"})
	fake.Seed(cloudflaretest.Record{Type: "CNAME", Name: "www.home.example", Content: "home.example"})

	for host, want := range map[string]string{
		"mixed.home.example":   "names 198.51.100.20, not this machine",
		"moved.home.example":   "names 198.51.100.20, not this machine",
		"www.home.example":     "is a CNAME to home.example",
		"nothing.home.example": "has no A or AAAA record",
		"shop.nowhere.test":    "no zone",
	} {
		if _, err := m.Droppable(ctx, host, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", host, err, want)
		}
	}

	d, err := m.Droppable(ctx, "loom.home.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.String() != "A 203.0.113.10 (bedrock: loom on bedrock-lane), AAAA 2001:db8::1" || d.Zone != "home.example" {
		t.Fatalf("%+v: %s", d, d)
	}
	dropped, err := m.DropRecords(ctx, d)
	if err != nil || strings.Join(dropped, ",") != "A 203.0.113.10,AAAA 2001:db8::1" {
		t.Fatalf("dropped %v %v", dropped, err)
	}
	// Again, as a resumed operation would: nothing more to do.
	if dropped, err := m.DropRecords(ctx, d); err != nil || len(dropped) != 0 {
		t.Fatalf("again: %v %v", dropped, err)
	}
	var left []string
	for _, r := range fake.Records() {
		left = append(left, r.Type+" "+r.Name)
	}
	if got := strings.Join(left, ", "); got != "A *.home.example, TXT loom.home.example, A mixed.home.example, A mixed.home.example, A moved.home.example, CNAME www.home.example" {
		t.Fatalf("left: %s", got)
	}

	// The wildcard goes only by its own name.
	d, err = m.Droppable(ctx, "*.home.example", nil)
	if err != nil || len(d.Records) != 1 {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestADropStopsWhenTheRecordMovedSinceThePlan(t *testing.T) {
	ctx := context.Background()
	m, fake := setup(t)
	seeded := fake.Seed(cloudflaretest.Record{Type: "A", Name: "loom.home.example", Content: here})
	d, err := m.Droppable(ctx, "loom.home.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Pointed at the new machine between the plan and the apply.
	if err := m.CF.Update(ctx, seeded.ZoneID, cloudflare.Record{ID: seeded.ID, Type: "A", Name: "loom.home.example", Content: "198.51.100.20"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DropRecords(ctx, d); err == nil || !strings.Contains(err.Error(), "changed since the plan") {
		t.Fatalf("%v", err)
	}
	if len(fake.Records()) != 1 {
		t.Fatal("the moved record was deleted")
	}
}

// Only what helios made for the app here, and what still points here, goes.
// Whoever took the app away reads why anything else is still there.
func TestRemoveSaysWhyItLeavesARecord(t *testing.T) {
	const ours = "bedrock: site on bedrock-lane"
	for name, test := range map[string]struct {
		record cloudflaretest.Record
		host   string
		lost   bool // the machine can't tell its own addresses
		says   string
	}{
		"it goes":                       {record: cloudflaretest.Record{Type: "A", Content: here, Comment: ours}},
		"it was pointed elsewhere":      {record: cloudflaretest.Record{Type: "A", Content: "203.0.113.9", Comment: ours}, says: "www.example.com's A record stays: it points at 203.0.113.9, not at this machine"},
		"it is another name now":        {record: cloudflaretest.Record{Type: "CNAME", Content: "pages.example.net", Comment: ours}, says: "www.example.com's CNAME record stays: it leads to pages.example.net, and helios makes only A records"},
		"another app has it":            {record: cloudflaretest.Record{Type: "AAAA", Content: "2001:db8::1", Comment: "bedrock: api on bedrock-lane"}, says: "www.example.com's AAAA record stays: helios made it for api on bedrock-lane"},
		"someone made it":               {record: cloudflaretest.Record{Type: "A", Content: here, Comment: "for the newsletter"}, says: "www.example.com's A record stays: helios didn't make it"},
		"it is no address":              {record: cloudflaretest.Record{Type: "TXT", Content: "v=spf1 -all"}},
		"no zone holds the host":        {host: "www.example.org", says: "www.example.org's record stays: no zone for www.example.org among 2 zone(s) the token can see"},
		"the machine's address is lost": {record: cloudflaretest.Record{Type: "A", Content: here, Comment: ours}, lost: true, says: "www.example.com's A record stays: this machine's public address is unknown, so nobody can tell whether it points here"},
	} {
		t.Run(name, func(t *testing.T) {
			m, fake := setup(t)
			if test.lost {
				m.Addresses = nil
			}
			host := "www.example.com"
			if test.host != "" {
				host = test.host
			} else {
				test.record.Name = host
				fake.Seed(test.record)
			}
			removed, stays, err := m.Remove(context.Background(), "site", []string{host}, nil)
			if err != nil || strings.Join(stays, "\n") != test.says {
				t.Errorf("stays %q, %v; want %q", stays, err, test.says)
			}
			if goes := name == "it goes"; goes != (len(removed) == 1) || goes != (test.host == "" && len(fake.Records()) == 0) {
				t.Errorf("removed %q, left %+v", removed, fake.Records())
			}
		})
	}
}
