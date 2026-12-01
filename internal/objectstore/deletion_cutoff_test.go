package objectstore

import (
	"testing"
	"time"
)

// A guarded purge may accept a write exactly at the cutoff. An undated
// version on a later page leaves the entire bucket untouched.
func TestBucketDeletionRequiresAKnownWriteTimeThroughTheCutoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		at      time.Time
		allowed bool
	}{
		{"at cutoff", removedAt, true},
		{"unknown", time.Time{}, false},
	} {
		t.Run("S3 version/"+tc.name, func(t *testing.T) {
			fake, store := s3Fixture(t)
			b := Bucket{Name: "helios-site"}
			files := fake.buckets[b.Name]
			files[len(files)-1].at = tc.at
			deleted, err := store.DeleteBucket(t.Context(), b, Check{NotWrittenSince: removedAt})
			checkCutoffResult(t, tc.allowed, deleted, err, fake.deletes)
		})
		t.Run("S3 multipart/"+tc.name, func(t *testing.T) {
			fake, store := s3Fixture(t)
			b := Bucket{Name: "helios-site"}
			fake.uploads[b.Name] = []s3Upload{{Key: "data/pack", UploadID: "fixture", Initiated: tc.at}}
			deleted, err := store.DeleteBucket(t.Context(), b, Check{NotWrittenSince: removedAt})
			checkCutoffResult(t, tc.allowed, deleted, err, fake.deletes)
			if !tc.allowed && len(fake.uploads[b.Name]) != 1 {
				t.Fatal("the undated multipart upload was cancelled")
			}
		})
		t.Run("B2 version/"+tc.name, func(t *testing.T) {
			fake, store := b2Fixture(t)
			b := Bucket{Name: "helios-site", ID: "b-site"}
			at := tc.at
			if at.IsZero() {
				// B2 uses integer milliseconds. A missing timestamp decodes to zero.
				at = time.UnixMilli(0)
			}
			files := fake.files[b.ID]
			files[len(files)-1].at = at
			deleted, err := store.DeleteBucket(t.Context(), b, Check{NotWrittenSince: removedAt})
			checkCutoffResult(t, tc.allowed, deleted, err, fake.deletes)
		})
	}
}

func checkCutoffResult(t *testing.T, allowed bool, deleted Deleted, err error, requests []string) {
	t.Helper()
	if allowed {
		if err != nil || !deleted.Bucket {
			t.Fatalf("write at the cutoff blocked deletion: %+v, %v", deleted, err)
		}
	} else if err == nil || deleted != (Deleted{}) || len(requests) != 0 {
		t.Fatalf("undated write allowed deletion: %+v, %v, requests %v", deleted, err, requests)
	}
}
