package app

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// This value was calculated independently from the portable v1 capture
// format. Keep readers and writers interoperable across host upgrades.
func TestPortableRestoreProofV1(t *testing.T) {
	p := appBackupProvenance{Format: 1, App: "site", Revision: "revision", SecretsVersion: 3,
		ManifestSHA256: strings.Repeat("a", 64), CapturedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	const encoded = "a3ebedfba22e336ce336f0fda787e63d72007cf77f8d6855302376fb18f9246a"
	mac, err := snapshotSecretMAC(p, []string{"DATA_KEY"}, map[string]string{
		"DATA_KEY": "fixture-value", "UNRELATED": "destination-only",
	}, "fixture-password")
	if err != nil || hex.EncodeToString(mac) != encoded {
		t.Errorf("writer produced a different portable proof: %v", err)
	}
	var wire map[string]json.RawMessage
	data, err := json.Marshal(appSnapshotMetadata{appBackupProvenance: p, SecretMAC: encoded})
	if err != nil || json.Unmarshal(data, &wire) != nil || string(wire["restore_keys_mac"]) != `"`+encoded+`"` || len(wire) != 7 {
		t.Error("writer must publish exactly the v1 metadata fields")
	}
	var read appSnapshotMetadata
	if err := json.Unmarshal([]byte(`{"restore_keys_mac":"`+encoded+`"}`), &read); err != nil || read.SecretMAC != encoded {
		t.Error("reader did not recognize the v1 proof field")
	}
}
