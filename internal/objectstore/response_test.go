package objectstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStorageResponseErrorsKeepOnlyKnownClassifications(t *testing.T) {
	const note = "FixturePrivateNote"
	for _, kind := range []string{"b2", "s3"} {
		known := "access_denied"
		if kind == "s3" {
			known = "AccessDenied"
		}
		for _, tc := range []struct {
			name, code, wantCode string
			status               int
		}{
			{"known refusal", known, known, http.StatusForbidden},
			{"unknown refusal", note, "", http.StatusForbidden},
			{"invalid listing", "", "", http.StatusOK},
			{"invalid redirect", "", "", http.StatusFound},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.status == http.StatusFound {
						w.Header().Set("Location", "http://example.invalid:"+note)
					}
					w.WriteHeader(tc.status)
					switch {
					case tc.status == http.StatusFound:
					case tc.status == http.StatusOK && kind == "s3":
						fmt.Fprintf(w, "<ListVersionsResult><Version><Size>%s</Size></Version></ListVersionsResult>", note)
					case tc.status == http.StatusOK:
						fmt.Fprintf(w, `{"files":[{"contentLength":"%s"}]}`, note)
					case kind == "s3":
						fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", tc.code, note)
					default:
						fmt.Fprintf(w, `{"code":"%s","message":"%s"}`, tc.code, note)
					}
				}))
				defer server.Close()
				store, err := New(Config{Kind: kind, Endpoint: server.URL, KeyID: "id", Key: "key"})
				if err != nil {
					t.Fatal(err)
				}
				nowait := func(context.Context, int) error { return nil }
				switch c := store.(type) {
				case *b2:
					c.api, c.account, c.token, c.wait = server.URL, "account", "token", nowait
				case *s3:
					c.wait = nowait
				}
				_, err = store.Usage(t.Context(), Bucket{ID: "id", Name: "bucket"})
				if err == nil || strings.Contains(err.Error(), note) {
					t.Fatalf("unexpected storage error: %v", err)
				}
				if tc.status == http.StatusForbidden {
					var refusal *APIError
					if !errors.As(err, &refusal) || refusal.Status != tc.status || refusal.Code != tc.wantCode {
						t.Fatalf("lost storage refusal classification: %v", err)
					}
				}
			})
		}
	}
}

func TestS3UnexpectedListingErrorOmitsTheProviderElement(t *testing.T) {
	fake, store := s3Fixture(t)
	answer := "<FixturePrivateNote/>"
	fake.answer = &answer
	if _, err := store.Usage(t.Context(), Bucket{Name: "helios-site"}); err == nil || strings.Contains(err.Error(), "FixturePrivateNote") {
		t.Fatalf("unexpected listing error: %v", err)
	}
}
