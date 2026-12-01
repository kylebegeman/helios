package watch

import (
	"testing"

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
