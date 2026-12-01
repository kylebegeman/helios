package app

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBucketCleanupRequiresEvidenceForPacksAndRepositoryMetadata(t *testing.T) {
	const app, bucket = "blog", "helios-blog"
	local := "snapshots/" + snapshotOf("vps", app)
	// A second machine uploaded a valid restic pack before the removal,
	// then its backup stopped before publishing a snapshot.
	hash := snapshotOf("other", "interrupted pack")
	pack := "data/" + hash[:2] + "/" + hash
	key := "keys/" + snapshotOf("other", "repository key")
	for _, tc := range []struct {
		name  string
		files []string
	}{
		{"uncommitted pack", []string{pack}},
		{"index", []string{"index/" + hash}},
		{"lock", []string{"locks/" + hash}},
		{"config versions", []string{"config", "config"}},
		{"key versions", []string{key, key}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFixture(t)
			f.removed(app, storageDay)
			before := append(slices.Clone(tc.files), local)
			b := f.account.buckets[bucket]
			b.keys = slices.Clone(before)
			b.lastWrite = storageDay.Add(-24 * time.Hour)
			check := func(label string) {
				t.Helper()
				left, hold := f.account.buckets[bucket], f.tombstone(app)
				if left == nil || !slices.Equal(left.keys, before) || hold == nil || !strings.Contains(hold.Problem, "storage provider") {
					t.Errorf("%s: bucket %+v, tombstone %+v; want all original objects held for provider review", label, left, hold)
				}
			}
			f.now = storageDay.Add(24 * time.Hour)
			if out, err := f.sweep(); err != nil {
				t.Fatal(err, out)
			}
			check("before expiry")
			for attempt := range 2 {
				if _, err := f.run(StoragePurgeKind, StorageAppInput{App: app}); err == nil {
					t.Errorf("purge attempt %d authorized an object without a local writer record", attempt+1)
				}
				check("manual purge")
			}
			f.now = storageDay.Add(BucketExpiry)
			if out, err := f.sweep(); err != nil {
				t.Fatal(err, out)
			}
			check("nightly expiry")
		})
	}
}

func TestLateResticPackSurvivesPurgeAndRetry(t *testing.T) {
	const app, bucket = "blog", "helios-blog"
	f := newStorageFixture(t)
	f.removed(app, storageDay)
	b := f.account.buckets[bucket]
	b.keys = []string{"snapshots/" + snapshotOf("vps", app)}
	pack := snapshotOf("other", "pack missing from first listing")
	name := "data/" + pack[:2] + "/" + pack
	b.arrives = name
	for attempt := range 2 {
		_, err := f.run(StoragePurgeKind, StorageAppInput{App: app})
		left := f.account.buckets[bucket]
		if err == nil || left == nil || !slices.Contains(left.keys, name) || f.tombstone(app) == nil {
			t.Fatalf("attempt %d: foreign pack lost or purge accepted: bucket %+v, error %v", attempt+1, left, err)
		}
	}
}
