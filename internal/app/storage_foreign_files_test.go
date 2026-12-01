package app

import (
	"slices"
	"strings"
	"testing"
)

func TestPurgePreservesFilesOutsideTheResticLayout(t *testing.T) {
	const app, bucket = "blog", "helios-blog"
	for _, key := range []string{
		"snapshots-archive/ledger", "other/snapshots/archive", "config.bak",
		"data/reports/ledger", "data/aa/" + strings.Repeat("b", 64),
		"index/notes", "keys/backup.json", "locks/another-app/lock",
	} {
		for _, arrival := range []string{"in inventory", "during deletion"} {
			t.Run(key+"/"+arrival, func(t *testing.T) {
				f := newStorageFixture(t)
				f.removed(app, storageDay)
				f.localRemainder(app)
				b := f.account.buckets[bucket]
				if arrival == "in inventory" {
					b.keys = append(b.keys, key)
				} else {
					b.arrives = key
				}
				before := slices.Clone(b.keys)
				_, err := f.run(StoragePurgeKind, StorageAppInput{App: app})
				left := f.account.buckets[bucket]
				if err == nil || left == nil || !slices.Contains(left.keys, key) || f.tombstone(app) == nil {
					t.Fatalf("purge with foreign key %q: bucket %+v, tombstone %+v, error %v", key, left, f.tombstone(app), err)
				}
				if arrival == "in inventory" && !slices.Equal(left.keys, before) {
					t.Fatalf("initial inventory contained a foreign file yet files were deleted: %v", left.keys)
				}
			})
		}
	}
}
