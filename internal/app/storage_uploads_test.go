package app

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/objectstore"
)

func TestStorageCleanupRequiresACompleteInventoryWithoutUnfinishedUploads(t *testing.T) {
	const complete = "<ListMultipartUploadsResult><IsTruncated>false</IsTruncated></ListMultipartUploadsResult>"
	const plain = "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>"
	snapshot := "snapshots/" + snapshotOf("vps", "blog")
	pending := fmt.Sprintf("<ListMultipartUploadsResult><IsTruncated>false</IsTruncated><Upload><Key>%s</Key><UploadId>other-writer</UploadId><Initiated>%s</Initiated></Upload></ListMultipartUploadsResult>", snapshot, storageDay.Format(time.RFC3339))
	for _, tc := range []struct {
		name, uploads string
		status        int
		allow         bool
	}{
		{"unavailable listing", "", http.StatusNotImplemented, false},
		{"plain answer to multipart listing", plain, http.StatusOK, false},
		{"unfinished upload at local snapshot name", pending, http.StatusOK, false},
		{"confirmed empty bucket", complete, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFixture(t)
			f.removed("blog", storageDay)
			session, err := f.watch.open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete:
					deletes.Add(1)
					if r.URL.Path != "/helios-blog" || r.URL.RawQuery != "" || !tc.allow {
						t.Errorf("unexpected deletion %s", r.URL)
						http.Error(w, "unexpected deletion", http.StatusForbidden)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && r.URL.Path == "/helios-blog" && r.URL.Query().Has("uploads"):
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.uploads)
				case r.Method == http.MethodGet && r.URL.Path == "/helios-blog" && r.URL.Query().Has("versions"):
					io.WriteString(w, "<ListVersionsResult><IsTruncated>false</IsTruncated>")
					if tc.uploads == pending {
						fmt.Fprintf(w, "<Version><Key>%s</Key><VersionId>complete</VersionId><LastModified>%s</LastModified></Version>", snapshot, storageDay.Format(time.RFC3339))
					}
					io.WriteString(w, "</ListVersionsResult>")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			session.obj, err = objectstore.New(objectstore.Config{Kind: "s3", Endpoint: server.URL, KeyID: "id", Key: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			why, err := session.settle(ctx, ctx, *f.tombstone("blog"), true, true, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if tc.allow {
				if why != "" || deletes.Load() != 1 || f.tombstone("blog") != nil {
					t.Fatalf("empty bucket hold %q, DELETE requests %d", why, deletes.Load())
				}
				return
			}
			remaining := f.tombstone("blog")
			if deletes.Load() != 0 || remaining == nil || !strings.Contains(why, "upload") || !strings.Contains(why, "storage provider") || remaining.Problem != why {
				t.Fatalf("hold %q, tombstone %+v, DELETE requests %d", why, remaining, deletes.Load())
			}
		})
	}
}
