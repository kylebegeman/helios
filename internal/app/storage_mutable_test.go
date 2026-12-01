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

// Exercise the S3 refusal through the watch so a permanent hold is reported
// before expiry and an interrupted cleanup remains visible on a kept bucket.
func TestStorageWatchReportsMutableS3ObjectsBeforeExpiry(t *testing.T) {
	for _, tc := range []struct {
		name, want    string
		kept, partial bool
	}{
		{"waiting", "storage provider", false, false},
		{"kept", "", true, false},
		{"partly deleted", "its deletion was started and did not finish", false, true},
		{"kept and partly deleted", "its deletion was started and did not finish", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFixture(t)
			f.removed("blog", storageDay)
			if tc.kept {
				if err := f.store.KeepStorageTombstone(t.Context(), "blog", storageDay); err != nil {
					t.Fatal(err)
				}
			}
			files := []string{"snapshots/" + snapshotOf("vps", "blog")}
			if !tc.partial {
				files = append([]string{"config"}, files...)
			}
			var deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete:
					deletes.Add(1)
					http.Error(w, "unexpected DELETE", http.StatusForbidden)
				case r.Method != http.MethodGet:
					t.Errorf("unexpected method %s", r.Method)
					http.Error(w, "unexpected method", http.StatusBadRequest)
				case r.URL.Path == "/":
					io.WriteString(w, "<ListAllMyBucketsResult><Owner><ID>owner</ID></Owner><Buckets><Bucket><Name>helios-blog</Name></Bucket></Buckets></ListAllMyBucketsResult>")
				case r.URL.Path == "/helios-blog" && r.URL.Query().Has("uploads"):
					io.WriteString(w, "<ListMultipartUploadsResult><IsTruncated>false</IsTruncated></ListMultipartUploadsResult>")
				case r.URL.Path == "/helios-blog" && r.URL.Query().Has("versions"):
					io.WriteString(w, "<ListVersionsResult><IsTruncated>false</IsTruncated>")
					for _, key := range files {
						fmt.Fprintf(w, "<Version><Key>%s</Key><VersionId>null</VersionId><LastModified>%s</LastModified></Version>", key, storageDay.Format(time.RFC3339))
					}
					io.WriteString(w, "</ListVersionsResult>")
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			f.watch.Objects = func(cfg objectstore.Config) (objectstore.Store, error) {
				cfg.Endpoint = server.URL
				return objectstore.New(cfg)
			}
			f.now = storageDay.Add(24 * time.Hour)
			if err := f.watch.expire(t.Context(), nil, io.Discard); err != nil {
				t.Fatal(err)
			}
			problem := f.tombstone("blog").Problem
			if (tc.want == "" && problem != "") || !strings.Contains(problem, tc.want) ||
				(tc.partial && !strings.Contains(problem, "storage provider")) {
				t.Errorf("waiting bucket problem %q, want %q", problem, tc.want)
			}
			if _, err := f.run(StoragePurgeKind, StorageAppInput{App: "blog"}); err == nil || !strings.Contains(err.Error(), "storage provider") || deletes.Load() != 0 {
				t.Fatalf("purge error %v, DELETE requests %d", err, deletes.Load())
			}
		})
	}
}
