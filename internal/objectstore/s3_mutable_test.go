package objectstore

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
)

// The upload and older versions have stable IDs. A mutable slot anywhere in
// the initial inventory must keep all of them, even on a later page.
func TestS3GuardedDeletionKeepsObjectsWithoutImmutableVersions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		plain  bool
		marker bool
		check  Check
	}{
		{"plain with cutoff", true, false, Check{NotWrittenSince: removedAt}},
		{"null version with name check", false, false, Check{Key: func(string) error { return nil }}},
		{"null marker with whole bucket check", false, true, Check{Whole: func() error { return nil }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, store := s3Fixture(t)
			b := Bucket{Name: "helios-site"}
			fake.versions = !tc.plain
			objects := fake.buckets[b.Name]
			if tc.plain {
				for i := range objects {
					objects[i].version, objects[i].marker = "", false
				}
			} else {
				objects[len(objects)-1].version, objects[len(objects)-1].marker = "null", tc.marker
			}
			before := slices.Clone(objects)
			upload := s3Upload{Key: "data/cc/half", UploadID: "u1", Initiated: removedAt.Add(-time.Hour)}
			fake.uploads[b.Name] = []s3Upload{upload}
			if err := store.Examine(t.Context(), b, tc.check); err == nil {
				t.Error("examination reported the bucket could be deleted safely")
			}
			done, err := store.DeleteBucket(t.Context(), b, tc.check)
			if err == nil || done != (Deleted{}) || fake.deleteRequests != 0 ||
				!slices.Equal(fake.buckets[b.Name], before) || !slices.Equal(fake.uploads[b.Name], []s3Upload{upload}) {
				t.Fatalf("deleted %+v, error %v, DELETE requests %d, remaining objects %v, uploads %v",
					done, err, fake.deleteRequests, fake.buckets[b.Name], fake.uploads[b.Name])
			}
		})
	}
}

func TestS3GuardedDeletionPreservesAMutableSlotThatAppearsAfterInspection(t *testing.T) {
	fake, store := s3Fixture(t)
	b := Bucket{Name: "helios-site"}
	old := fakeObject{key: "config", version: "v1", size: 20, at: removedAt}
	late := fakeObject{key: "data/new", version: "null", size: 30, at: removedAt}
	replacement := late
	replacement.at = removedAt.Add(time.Hour)
	fake.buckets[b.Name] = []fakeObject{old}
	check := Check{
		NotWrittenSince: removedAt,
		Whole: func() error {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			fake.buckets[b.Name] = append(fake.buckets[b.Name], late)
			// Replace the null slot immediately after the deletion page is
			// listed. DELETE with versionId=null would take the new write.
			fake.afterList = func() { fake.buckets[b.Name][1] = replacement }
			return nil
		},
	}
	done, err := store.DeleteBucket(t.Context(), b, check)
	if err == nil || done != (Deleted{}) || fake.deleteRequests != 0 ||
		!slices.Contains(fake.buckets[b.Name], old) || !slices.Contains(fake.buckets[b.Name], replacement) {
		t.Fatalf("deleted %+v, error %v, DELETE requests %d, remaining objects %v", done, err, fake.deleteRequests, fake.buckets[b.Name])
	}
}

func TestS3GuardedDeletionOfAnEmptyPlainBucket(t *testing.T) {
	for _, name := range []string{"stays empty", "write before bucket deletion"} {
		t.Run(name, func(t *testing.T) {
			fake, store := plainFixture(t)
			fake.versions = false
			b := Bucket{Name: "helios-site"}
			fake.buckets[b.Name] = nil
			late := fakeObject{key: "new", at: removedAt.Add(time.Hour)}
			check := Check{NotWrittenSince: removedAt}
			if name == "write before bucket deletion" {
				check.Whole = func() error {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					fake.afterList = func() { fake.buckets[b.Name] = append(fake.buckets[b.Name], late) }
					return nil
				}
			}
			done, err := store.DeleteBucket(t.Context(), b, check)
			if name == "stays empty" {
				if err != nil || !done.Bucket || fake.deleteRequests != 1 {
					t.Fatalf("deleted %+v, error %v, DELETE requests %d", done, err, fake.deleteRequests)
				}
				return
			}
			var refusal *APIError
			if !errors.As(err, &refusal) || refusal.Status != http.StatusConflict || refusal.Code != "BucketNotEmpty" ||
				done != (Deleted{}) || fake.deleteRequests != 1 || !slices.Contains(fake.buckets[b.Name], late) {
				t.Fatalf("deleted %+v, error %v, DELETE requests %d, remaining objects %v", done, err, fake.deleteRequests, fake.buckets[b.Name])
			}
		})
	}
}
