package cloudflare_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/kylebegeman/helios/internal/cloudflare"
)

func TestCloudflareListsValidatePageBounds(t *testing.T) {
	for _, list := range []string{"zones", "records"} {
		listPage := func(t *testing.T, c *cloudflare.Client) (int, error) {
			if list == "zones" {
				got, err := c.Zones(t.Context())
				return len(got), err
			}
			got, err := c.Records(t.Context(), "zone", "")
			return len(got), err
		}
		for _, tc := range []struct {
			name       string
			resultInfo string
			rows       int
			maxCalls   int
			wantRows   int // negative for a refused listing
		}{
			{"two pages", `{"page":%d,"total_pages":2}`, 1, 2, 2},
			{"excessive total", `{"page":%d,"total_pages":1000000}`, 1, 1, -1},
			{"negative total", `{"page":%d,"total_pages":-1}`, 1, 1, -1},
			{"stale page", `{"page":1,"total_pages":2}`, 1, 2, -1},
			{"oversized page", `{"page":%d,"total_pages":1}`, 101, 1, -1},
			{"empty nonterminal page", `{"page":%d,"total_pages":2}`, 0, 1, -1},
		} {
			t.Run(list+"/"+tc.name, func(t *testing.T) {
				requests := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests++
					page, err := strconv.Atoi(r.URL.Query().Get("page"))
					if err != nil || page != requests || page > tc.maxCalls {
						t.Errorf("unexpected page request %d", page)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					info := strings.ReplaceAll(tc.resultInfo, "%d", strconv.Itoa(page))
					items := make([]string, tc.rows)
					for i := range items {
						items[i] = fmt.Sprintf(`{"id":"r%[1]d-%[2]d","name":"r%[1]d-%[2]d.example.com","type":"TXT"}`, page, i)
					}
					fmt.Fprintf(w, `{"success":true,"result":[%s],"result_info":%s}`, strings.Join(items, ","), info)
				}))
				defer srv.Close()
				c := cloudflare.New("")
				c.Base = srv.URL
				count, err := listPage(t, c)
				if tc.wantRows < 0 {
					if err == nil || count != 0 {
						t.Fatalf("invalid listing returned %d rows, error %v", count, err)
					}
				} else if err != nil || count != tc.wantRows {
					t.Fatalf("listing returned %d rows, error %v", count, err)
				}
			})
		}
	}
}

func TestRecordListChecksOptionalZoneIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		wantValid      bool
	}{
		{"omitted", "", true},
		{"selected zone", `,"zone_id":"zone-a"`, true},
		{"other zone", `,"zone_id":"zone-b"`, false},
		{"empty value", `,"zone_id":""`, false},
		{"null value", `,"zone_id":null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/zones/zone-a/dns_records" {
					t.Errorf("unexpected list path %s", r.URL.Path)
				}
				fmt.Fprintf(w, `{"success":true,"result":[{"id":"r1","name":"site.example.com","type":"A","content":"192.0.2.1"%s}]}`, tc.metadata)
			}))
			defer srv.Close()
			c := cloudflare.New("")
			c.Base = srv.URL
			for _, name := range []string{"site.example.com", ""} {
				records, err := c.Records(t.Context(), "zone-a", name)
				if tc.wantValid && (err != nil || len(records) != 1 || records[0].ID != "r1") {
					t.Errorf("valid listing = %+v, %v", records, err)
				}
				if !tc.wantValid && (err == nil || len(records) != 0) {
					t.Errorf("inconsistent zone returned %d records, %v", len(records), err)
				}
			}
		})
	}
}

func TestCloudflareListsRequireCompleteResults(t *testing.T) {
	row := `{"id":"r1","name":"site.example.com","type":"A","content":"192.0.2.1"}`
	for _, tc := range []struct {
		name, fields string
		valid        bool
	}{
		{"empty", `"result":[]`, true},
		{"empty with totals", `"result":[],"result_info":{"page":1,"count":0,"total_count":0,"total_pages":0}`, true},
		{"single page", `"result":[` + row + `],"result_info":{"page":1,"count":1,"total_count":1,"total_pages":1}`, true},
		{"null", `"result":null`, false},
		{"missing result", `"errors":[]`, false},
		{"empty with items reported", `"result":[],"result_info":{"page":1,"count":0,"total_count":1,"total_pages":1}`, false},
		{"zero pages with a record", `"result":[` + row + `],"result_info":{"page":1,"total_pages":0}`, false},
		{"partial list without total pages", `"result":[],"result_info":{"page":1,"total_count":1}`, false},
		{"complete list without total pages", `"result":[` + row + `],"result_info":{"page":1,"total_count":1}`, true},
		{"wrong page count", `"result":[` + row + `],"result_info":{"page":1,"count":0,"total_count":1,"total_pages":1}`, false},
		{"duplicate ID", `"result":[` + row + `,` + row + `]`, false},
		{"missing name", `"result":[{"id":"r1","type":"A","content":"192.0.2.1"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"success":true,%s}`, tc.fields)
			}))
			defer srv.Close()
			c := cloudflare.New("")
			c.Base = srv.URL
			_, zonesErr := c.Zones(t.Context())
			_, recordsErr := c.Records(t.Context(), "zone", "")
			if (zonesErr == nil) != tc.valid || (recordsErr == nil) != tc.valid {
				t.Fatalf("zones: %v, records: %v, want valid %t", zonesErr, recordsErr, tc.valid)
			}
		})
	}
}
