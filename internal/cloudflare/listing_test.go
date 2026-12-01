package cloudflare

import "testing"

func TestListingBoundsTheCombinedPageSize(t *testing.T) {
	env := &envelope{Result: []byte("[]")}
	list := listing{bytes: maxListBytes - len(env.Result)}
	if _, err := list.more(env, 1, 0, zonesPerPage); err != nil {
		t.Fatalf("the last bytes within the limit were refused: %v", err)
	}
	if _, err := list.more(env, 1, 0, zonesPerPage); err == nil {
		t.Fatal("accepted result data beyond the combined page limit")
	}
}
