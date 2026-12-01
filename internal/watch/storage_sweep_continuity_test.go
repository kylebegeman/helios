package watch

import (
	"testing"
	"time"

	"github.com/kylebegeman/helios/internal/state"
)

func TestAStoppedSweepStaysOpenAcrossAProlongedOutage(t *testing.T) {
	s := newStorageWatch(t)
	sample := state.StorageSample{Bucket: "helios-site", Owner: "site", StoredBytes: storageGiB, Snapshots: 1}
	s.night(storageFirstNight, 0, sample)
	for _, days := range []int{3, 8, 45} {
		*s.now = storageFirstNight.AddDate(0, 0, days)
		s.rounds(3)
		if s.open(storageSweepKey) == nil {
			t.Fatalf("after %d days without a sweep, the incident is closed", days)
		}
	}
	s.night(storageFirstNight, 46, sample)
	s.rounds(2)
	if s.open(storageSweepKey) != nil {
		t.Fatal("fresh measurements did not clear the stopped-sweep incident")
	}
}

func TestAnUnreadableSweepDoesNotRecoverItsIncident(t *testing.T) {
	for _, tc := range []struct {
		name, damage, repair string
	}{
		{"measurements", "ALTER TABLE storage_samples RENAME COLUMN stored_bytes TO damaged", "ALTER TABLE storage_samples RENAME COLUMN damaged TO stored_bytes"},
		{"operation journal", "UPDATE operations SET interruptions='unreadable' WHERE id='op-1'", "UPDATE operations SET interruptions=0 WHERE id='op-1'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStorageWatch(t)
			recordSweep(t, s.w.Store, "op-1", s.now.Add(-time.Hour), state.Failed, "measurement interrupted")
			s.rounds(3)
			open := s.open(storageSweepKey)
			if open == nil {
				t.Fatal("the failed sweep did not open an incident")
			}

			alterState(t, s.w.Store, tc.damage)
			s.rounds(3)
			if held := s.open(storageSweepKey); held == nil || held.ID != open.ID {
				t.Fatal("the watch reported recovery while sweep records were unreadable")
			}
			alterState(t, s.w.Store, tc.repair)
			recordSweep(t, s.w.Store, "op-2", *s.now, state.Succeeded, "")
			s.rounds(2)
			if s.open(storageSweepKey) != nil {
				t.Fatal("the watch did not recover after a successful sweep")
			}
		})
	}
}
