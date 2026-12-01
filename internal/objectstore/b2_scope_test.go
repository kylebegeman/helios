package objectstore

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func b2ResponseClient(t *testing.T, serve http.HandlerFunc) *b2 {
	t.Helper()
	srv := httptest.NewServer(serve)
	t.Cleanup(srv.Close)
	return &b2{api: srv.URL, authURL: srv.URL + "/authorize", http: newHTTP(),
		account: "account", token: "token", wait: backoff}
}

func TestB2BucketListingRequiresUnambiguousBucketsInTheAccount(t *testing.T) {
	const first = `{"accountId":"account","bucketId":"id","bucketName":"name"}`
	for name, answer := range map[string]string{
		"missing list":    `{}`,
		"missing account": `{"buckets":[{"bucketId":"id","bucketName":"name"}]}`,
		"other account":   `{"buckets":[{"accountId":"other","bucketId":"id","bucketName":"name"}]}`,
		"same id":         `{"buckets":[` + first + `,{"accountId":"account","bucketId":"id","bucketName":"other"}]}`,
		"same name":       `{"buckets":[` + first + `,{"accountId":"account","bucketId":"other","bucketName":"name"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := b2ResponseClient(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, answer) })
			if buckets, err := c.Buckets(t.Context()); err == nil || len(buckets) != 0 {
				t.Fatalf("unexpected buckets %v, error %v", buckets, err)
			}
		})
	}
}

func TestB2ChecksTheWholePageScopeBeforeUsingFileVersions(t *testing.T) {
	for name, row := range map[string]string{
		"other bucket":    `{"action":"upload","bucketId":"other","accountId":"account","fileId":"id","fileName":"b"}`,
		"other account":   `{"action":"upload","bucketId":"bucket","accountId":"other","fileId":"id","fileName":"b"}`,
		"missing scope":   `{"action":"upload","fileId":"id","fileName":"b"}`,
		"missing file id": `{"action":"upload","bucketId":"bucket","accountId":"account","fileName":"b"}`,
		"missing name":    `{"action":"upload","bucketId":"bucket","accountId":"account","fileId":"id"}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := b2ResponseClient(t, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"files":[{"action":"upload","bucketId":"bucket","accountId":"account","fileId":"first","fileName":"a"},%s]}`, row)
			})
			checked := 0
			err := c.Examine(t.Context(), Bucket{ID: "bucket"}, Check{Key: func(string) error { checked++; return nil }})
			if err == nil || checked != 0 {
				t.Fatalf("used %d versions from an invalid page, error %v", checked, err)
			}
		})
	}
}

func TestB2ExamineRequiresAFileListing(t *testing.T) {
	c := b2ResponseClient(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "{}") })
	if err := c.Examine(t.Context(), Bucket{ID: "bucket"}, Check{}); err == nil {
		t.Fatal("a missing file listing passed examination as an empty bucket")
	}
}

func TestB2RenewalKeepsTheOriginalAccount(t *testing.T) {
	var lists atomic.Int32
	c := b2ResponseClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/authorize":
			json.NewEncoder(w).Encode(map[string]any{"accountId": "other", "authorizationToken": "other-token",
				"apiInfo": map[string]any{"storageApi": map[string]string{"apiUrl": "http://" + r.Host}}})
		case strings.HasSuffix(r.URL.Path, "/b2_list_buckets"):
			if lists.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"code":"expired_auth_token"}`)
				return
			}
			fmt.Fprint(w, `{"buckets":[]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	if _, err := c.Buckets(t.Context()); err == nil || lists.Load() != 1 || c.account != "account" || c.token != "token" {
		t.Fatalf("renewal changed session scope: account %s, lists %d, error %v", c.account, lists.Load(), err)
	}
}
