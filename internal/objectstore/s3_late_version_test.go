package objectstore

import (
	"slices"
	"strings"
	"testing"
)

func TestS3GuardedDeletionPreservesVersionsAbsentFromInspection(t *testing.T) {
	pack := fakeObject{key: "data/aa/" + strings.Repeat("a", 64), version: "pack-version", at: removedAt}
	snapshot := fakeObject{key: "snapshots/" + strings.Repeat("b", 64), version: "snapshot-version", at: removedAt}
	for _, tc := range []struct {
		name string
		page int
		late fakeObject
	}{
		{"new version of known pack", 10, fakeObject{key: pack.key, version: "next-pack-version", at: removedAt}},
		// The ID is familiar, but only as a version of the pack, not this index.
		{"new index on later page", 1, fakeObject{key: "index/" + strings.Repeat("c", 64), version: pack.version, at: removedAt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, store := s3Fixture(t)
			b := Bucket{Name: "helios-site"}
			fake.page = tc.page
			fake.buckets[b.Name] = []fakeObject{pack, snapshot}
			check := Check{NotWrittenSince: removedAt, Whole: func() error {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				fake.buckets[b.Name] = append(fake.buckets[b.Name], tc.late)
				return nil
			}}
			done, err := store.DeleteBucket(t.Context(), b, check)
			remaining := fake.buckets[b.Name]
			if err == nil || done.Bucket || !slices.Contains(remaining, tc.late) || !slices.Contains(remaining, snapshot) {
				t.Fatalf("deleted %+v, error %v, deletions %v, remaining %v", done, err, fake.deletes, remaining)
			}
			if tc.page == 10 && (done.Files != 0 || fake.deleteRequests != 0) {
				t.Fatalf("deleted from a page holding an unexamined version: %+v, deletes %v", done, fake.deletes)
			}

			// After the other writer removes its new version, a fresh
			// inspection must let cleanup finish the remaining local work.
			fake.mu.Lock()
			fake.buckets[b.Name] = slices.DeleteFunc(remaining, func(o fakeObject) bool { return o == tc.late })
			fake.mu.Unlock()
			done, err = store.DeleteBucket(t.Context(), b, Check{NotWrittenSince: removedAt})
			if err != nil || !done.Bucket {
				t.Fatalf("retry deleted %+v, error %v", done, err)
			}
		})
	}
}

func TestS3GuardedDeletionLeavesALateMultipartUploadForItsWriter(t *testing.T) {
	for _, name := range []string{"visible upload", "provider stops listing uploads"} {
		t.Run(name, func(t *testing.T) {
			fake, store := s3Fixture(t)
			b := Bucket{Name: "helios-site"}
			fake.buckets[b.Name] = nil
			original := s3Upload{Key: "data/aa/" + strings.Repeat("a", 64), UploadID: "original", Initiated: removedAt}
			late := original
			late.UploadID = "another-writer"
			fake.uploads[b.Name] = []s3Upload{original}
			check := Check{NotWrittenSince: removedAt, Whole: func() error {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				fake.uploads[b.Name] = append(fake.uploads[b.Name], late)
				if name == "provider stops listing uploads" {
					fake.uploadPage = func(int, string) string {
						return "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>"
					}
				}
				return nil
			}}
			done, err := store.DeleteBucket(t.Context(), b, check)
			// Only the exact upload inspected may be aborted. A known late upload
			// must prevent the bucket deletion request even if the provider would
			// accept one with unfinished uploads.
			if err == nil || done.Bucket || fake.deleteRequests != 1 || !slices.Equal(fake.uploads[b.Name], []s3Upload{late}) {
				t.Fatalf("deleted %+v, error %v, DELETE requests %d, remaining uploads %v", done, err, fake.deleteRequests, fake.uploads[b.Name])
			}
		})
	}
}
