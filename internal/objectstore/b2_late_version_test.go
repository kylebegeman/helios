package objectstore

import (
	"slices"
	"strings"
	"testing"
)

func TestB2GuardedDeletionPreservesVersionsAbsentFromInspection(t *testing.T) {
	pack := "data/aa/" + strings.Repeat("a", 64)
	index := "index/" + strings.Repeat("b", 64)
	snapshot := "snapshots/" + strings.Repeat("c", 64)
	for _, tc := range []struct{ name, key, action string }{
		{"new index", index, "upload"},
		{"new version of known pack", pack, "upload"},
		{"new unfinished upload at known pack", pack, "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, store := b2Fixture(t)
			bucket := Bucket{ID: "b-site", Name: "helios-site"}
			fake.page = 10 // The new version and the inspected versions share one deletion page.
			fake.files[bucket.ID] = []fakeB2File{
				{id: "pack-id", name: pack, action: "upload", at: removedAt},
				{id: "snapshot-id", name: snapshot, action: "upload", at: removedAt},
			}
			late := fakeB2File{id: "new-id", name: tc.key, action: tc.action, at: removedAt}
			check := Check{NotWrittenSince: removedAt, Whole: func() error {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				fake.files[bucket.ID] = append(fake.files[bucket.ID], late)
				return nil
			}}
			done, err := store.DeleteBucket(t.Context(), bucket, check)
			if err == nil || done != (Deleted{}) || fake.deleteRequests != 0 || !slices.Contains(fake.files[bucket.ID], late) {
				t.Fatalf("deleted %+v, error %v, deletion requests %d, deletions %v, remaining %v",
					done, err, fake.deleteRequests, fake.deletes, fake.files[bucket.ID])
			}
		})
	}
}

func TestB2CompletedSnapshotCannotAuthorizeAnUnfinishedUploadAtItsName(t *testing.T) {
	snapshot := "snapshots/" + strings.Repeat("a", 64)
	completed := fakeB2File{id: "completed", name: snapshot, action: "upload", size: 20, at: removedAt}
	pending := fakeB2File{id: "unfinished", name: snapshot, action: "start", at: removedAt}
	for _, tc := range []struct {
		name  string
		files []fakeB2File
	}{
		{"completed and unfinished", []fakeB2File{completed, pending}},
		{"only completed", []fakeB2File{completed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, store := b2Fixture(t)
			bucket := Bucket{ID: "b-site", Name: "helios-site"}
			fake.page = 1 // The unfinished upload follows the completed version on a later page.
			fake.files[bucket.ID] = slices.Clone(tc.files)
			check := Check{RequireCompletedUploads: true}
			examErr := store.Examine(t.Context(), bucket, check)
			done, err := store.DeleteBucket(t.Context(), bucket, check)
			if slices.Contains(tc.files, pending) {
				if examErr == nil || err == nil || done != (Deleted{}) || fake.deleteRequests != 0 || !slices.Equal(fake.files[bucket.ID], tc.files) {
					t.Fatalf("exam error %v, deleted %+v, error %v, deletion requests %d, remaining %v",
						examErr, done, err, fake.deleteRequests, fake.files[bucket.ID])
				}
			} else if examErr != nil || err != nil || !done.Bucket || done.Files != 1 || done.Bytes != completed.size {
				t.Fatalf("completed snapshot: exam error %v, deleted %+v, error %v", examErr, done, err)
			}
		})
	}
}
