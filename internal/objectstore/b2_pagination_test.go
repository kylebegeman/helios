package objectstore

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestB2RejectsNonadvancingOrIncompleteMarkersBeforeUsingThePage(t *testing.T) {
	type marker struct{ name, id string }
	for _, tc := range []struct {
		name    string
		markers []marker
	}{
		{"repeated", []marker{{"file", "v2"}, {"file", "v2"}}},
		{"older version marker repeated after another", []marker{{"file", "v3"}, {"file", "v2"}, {"file", "v3"}}},
		{"earlier name", []marker{{"b", "v1"}, {"a", "v2"}}},
		{"id without a name", []marker{{"", "v1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := 0
			c := b2ResponseClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if page >= len(tc.markers) {
					t.Error("requested a page beyond the invalid marker")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				m := tc.markers[page]
				page++
				answer := map[string]any{"files": []map[string]string{{
					"accountId": "account", "bucketId": "bucket", "fileId": fmt.Sprintf("v%d", page), "fileName": "a", "action": "upload",
				}}, "nextFileId": m.id}
				if m.name != "" {
					answer["nextFileName"] = m.name
				}
				json.NewEncoder(w).Encode(answer)
			})
			checked := 0
			err := c.Examine(t.Context(), Bucket{ID: "bucket"}, Check{Key: func(string) error { checked++; return nil }})
			if err == nil || checked != len(tc.markers)-1 {
				t.Fatalf("examined %d files before stopping, error %v", checked, err)
			}
		})
	}
}

func TestB2BoundsEmptyPagesWithAdvancingMarkers(t *testing.T) {
	page := 0
	c := b2ResponseClient(t, func(w http.ResponseWriter, _ *http.Request) {
		page++
		if page > maxEmptyPages+1 {
			t.Error("continued listing beyond the consecutive empty page limit")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"files":[],"nextFileName":"file%02d"}`, page)
	})
	if _, err := c.Usage(t.Context(), Bucket{ID: "bucket"}); err == nil {
		t.Fatal("an endless sequence of empty pages passed as a complete listing")
	}
}

func TestB2ContinuesFromAVersionOrANameAlone(t *testing.T) {
	page := 0
	c := b2ResponseClient(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct{ StartFileName, StartFileID string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		page++
		switch page {
		case 1:
			fmt.Fprint(w, `{"files":[],"nextFileName":"a","nextFileId":"v"}`)
		case 2:
			if in.StartFileName != "a" || in.StartFileID != "v" {
				t.Error("did not resume at the requested version")
			}
			fmt.Fprint(w, `{"files":[],"nextFileName":"b"}`)
		case 3:
			if in.StartFileName != "b" || in.StartFileID != "" {
				t.Error("did not clear the version when resuming at a name")
			}
			fmt.Fprint(w, `{"files":[{"accountId":"account","bucketId":"bucket","fileName":"b","fileId":"v2","action":"upload"}]}`)
		default:
			t.Error("requested a page beyond the end")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	if u, err := c.Usage(t.Context(), Bucket{ID: "bucket"}); err != nil || u.Files != 1 {
		t.Fatalf("usage %+v, error %v", u, err)
	}
}
