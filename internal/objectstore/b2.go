package objectstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// b2AuthURL is where every Backblaze B2 session starts. The answer names
// the API host the account lives on.
const b2AuthURL = "https://api.backblazeb2.com/b2api/v4/b2_authorize_account"

// b2Page is how many file versions one listing call asks for. Backblaze
// bills a listing per thousand files returned, so a larger page saves
// nothing.
const b2Page = 1000

type b2 struct {
	keyID, key string
	authURL    string
	http       *http.Client
	wait       func(context.Context, int) error

	// Set by authorize.
	account, token, api string
}

// b2Int reads an integer Backblaze may send as a number or, as its own
// examples show, as a quoted string.
type b2Int int64

func (n *b2Int) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	if text == "" || text == "null" {
		*n = 0
		return nil
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return errors.New("invalid storage integer")
	}
	*n = b2Int(v)
	return nil
}

func (c *b2) authorize(ctx context.Context) error {
	var out struct {
		AccountID string `json:"accountId"`
		Token     string `json:"authorizationToken"`
		APIInfo   struct {
			Storage struct {
				APIURL string `json:"apiUrl"`
			} `json:"storageApi"`
		} `json:"apiInfo"`
	}
	req := func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.authURL, nil)
		if err != nil {
			return nil, err
		}
		r.SetBasicAuth(c.keyID, c.key)
		return r, nil
	}
	if err := c.send(ctx, req, &out); err != nil {
		return fmt.Errorf("authorize with Backblaze: %w", err)
	}
	api := strings.TrimSuffix(out.APIInfo.Storage.APIURL, "/")
	if out.AccountID == "" || out.Token == "" || !c.validStorageURL(api) {
		return errors.New("authorize with Backblaze: the answer names no account, token or API address")
	}
	if c.account != "" && out.AccountID != c.account {
		return errors.New("authorize with Backblaze: the renewed session names a different account")
	}
	c.account, c.token, c.api = out.AccountID, out.Token, api
	return nil
}

// Backblaze returns a regional API origin. Bind its token to that
// provider before storing the session. An injected authorization service
// can issue a session only for its own origin.
func (c *b2) validStorageURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	if c.authURL == b2AuthURL {
		return u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") &&
			strings.HasSuffix(strings.ToLower(u.Hostname()), ".backblazeb2.com")
	}
	auth, err := url.Parse(c.authURL)
	return err == nil && u.Scheme == auth.Scheme && u.Host == auth.Host
}

// send runs one request, retrying while the store says it is busy.
func (c *b2) send(ctx context.Context, build func() (*http.Request, error), out any) error {
	var last error
	for n := 0; n < attempts; n++ {
		if n > 0 {
			if err := c.wait(ctx, n-1); err != nil {
				return errors.Join(last, err)
			}
		}
		req, err := build()
		if err != nil {
			return err
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = storageTransportError(err)
			continue
		}
		body, err := readBody(resp)
		if err != nil {
			last = err
			continue
		}
		if resp.StatusCode == http.StatusOK {
			if out == nil {
				return nil
			}
			if err := json.Unmarshal(body, out); err != nil {
				return errors.New("read storage answer: invalid B2 response")
			}
			return nil
		}
		var refusal struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(body, &refusal) != nil {
			refusal.Code = ""
		}
		last = newAPIError(resp.StatusCode, refusal.Code)
		if !retryable(resp.StatusCode) {
			return last
		}
	}
	return last
}

// call posts one API call, authorizing first and once more when the token
// has expired.
func (c *b2) call(ctx context.Context, name string, in, out any) error {
	if c.token == "" {
		if err := c.authorize(ctx); err != nil {
			return err
		}
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	post := func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.api+"/b2api/v4/"+name, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Authorization", c.token)
		r.Header.Set("Content-Type", "application/json")
		return r, nil
	}
	err = c.send(ctx, post, out)
	var refusal *APIError
	if errors.As(err, &refusal) && refusal.Status == http.StatusUnauthorized && (refusal.Code == "expired_auth_token" || refusal.Code == "bad_auth_token") {
		if err := c.authorize(ctx); err != nil {
			return err
		}
		err = c.send(ctx, post, out)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (c *b2) Account(ctx context.Context) (string, error) {
	if c.account == "" {
		if err := c.authorize(ctx); err != nil {
			return "", err
		}
	}
	return "b2:" + c.account, nil
}

func (c *b2) Buckets(ctx context.Context) ([]Bucket, error) {
	if _, err := c.Account(ctx); err != nil {
		return nil, err
	}
	var out struct {
		Buckets []struct {
			AccountID string `json:"accountId"`
			ID        string `json:"bucketId"`
			Name      string `json:"bucketName"`
		} `json:"buckets"`
	}
	if err := c.call(ctx, "b2_list_buckets", map[string]any{"accountId": c.account}, &out); err != nil {
		return nil, err
	}
	if out.Buckets == nil {
		return nil, errors.New("b2_list_buckets: missing bucket listing")
	}
	buckets := make([]Bucket, 0, len(out.Buckets))
	ids, names := map[string]bool{}, map[string]bool{}
	for _, b := range out.Buckets {
		if b.AccountID != c.account {
			return nil, errors.New("b2_list_buckets: bucket does not identify the requested account")
		}
		if strings.TrimSpace(b.ID) == "" || strings.TrimSpace(b.Name) == "" {
			return nil, errors.New("b2_list_buckets: a bucket without a name or an id")
		}
		if ids[b.ID] || names[b.Name] {
			return nil, errors.New("b2_list_buckets: duplicate bucket name or id")
		}
		ids[b.ID], names[b.Name] = true, true
		buckets = append(buckets, Bucket{Name: b.Name, ID: b.ID})
	}
	return buckets, nil
}

type b2File struct {
	AccountID string `json:"accountId"`
	BucketID  string `json:"bucketId"`
	ID        string `json:"fileId"`
	Name      string `json:"fileName"`
	Action    string `json:"action"`
	Length    b2Int  `json:"contentLength"`
	Uploaded  b2Int  `json:"uploadTimestamp"`
}

func (f b2File) uploadedAt() time.Time {
	if f.Uploaded <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(f.Uploaded)).UTC()
}

// versions walks every file version in a bucket: uploads, hide markers and
// unfinished large files, which the listing reports as "start".
func (c *b2) versions(ctx context.Context, b Bucket, each func([]b2File) error) error {
	if b.ID == "" {
		return errors.New("a Backblaze bucket needs its id")
	}
	in := map[string]any{"bucketId": b.ID, "maxFileCount": b2Page}
	var after markers
	empty := 0
	for {
		var out struct {
			Files        []b2File `json:"files"`
			NextFileName *string  `json:"nextFileName"`
			NextFileID   *string  `json:"nextFileId"`
		}
		if err := c.call(ctx, "b2_list_file_versions", in, &out); err != nil {
			return err
		}
		if out.Files == nil {
			return errors.New("b2_list_file_versions: missing file listing")
		}
		nextID := ""
		if out.NextFileID != nil {
			nextID = *out.NextFileID
			if out.NextFileName == nil || strings.TrimSpace(nextID) == "" {
				return errors.New("b2_list_file_versions: incomplete continuation for the next file version")
			}
		}
		if out.NextFileName != nil {
			name := *out.NextFileName
			if name == "" || after.passed(name, nextID) {
				return errors.New("b2_list_file_versions: the continuation marker did not advance")
			}
			if len(out.Files) > 0 {
				empty = 0
			} else if empty++; empty > maxEmptyPages {
				return errors.New("b2_list_file_versions: too many consecutive empty pages")
			}
			in["startFileName"] = name
			delete(in, "startFileId")
			if nextID != "" {
				in["startFileId"] = nextID
			}
		}
		// A delete addresses a version by name and ID alone. Validate the
		// scope and action of every row before using any part of the page.
		for _, f := range out.Files {
			if f.AccountID != c.account || f.BucketID != b.ID || strings.TrimSpace(f.ID) == "" || f.Name == "" {
				return errors.New("b2_list_file_versions: version does not identify a file in the requested bucket and account")
			}
			switch f.Action {
			case "upload", "hide", "start":
			default:
				return errors.New("b2_list_file_versions: unexpected action in a recursive file listing")
			}
		}
		if err := each(out.Files); err != nil {
			return err
		}
		if out.NextFileName == nil {
			return nil
		}
	}
}

func (c *b2) Usage(ctx context.Context, b Bucket) (Usage, error) {
	var u Usage
	err := c.versions(ctx, b, func(files []b2File) error {
		for _, f := range files {
			u.Files++
			u.Bytes += int64(f.Length)
			if at := f.uploadedAt(); at.After(u.LastWrite) {
				u.LastWrite = at
			}
		}
		return nil
	})
	return u, err
}

func (c *b2) examine(ctx context.Context, b Bucket, check Check, seen inspectedVersions) error {
	var uploadErr error
	if err := c.versions(ctx, b, func(files []b2File) error {
		for _, f := range files {
			if check.RequireCompletedUploads && f.Action == "start" {
				if uploadErr == nil {
					uploadErr = errUploadInProgress
				}
				continue
			}
			if err := check.file(f.Name, f.uploadedAt()); err != nil {
				return err
			}
			seen.record(f.Name, f.ID)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := check.whole(); err != nil {
		return err
	}
	return uploadErr
}

func (c *b2) Examine(ctx context.Context, b Bucket, check Check) error {
	return c.examine(ctx, b, check, nil)
}

func (c *b2) DeleteBucket(ctx context.Context, b Bucket, check Check) (Deleted, error) {
	var d Deleted
	// Read the whole bucket before deleting any of it, so a bucket that
	// does not pass loses nothing. The pages are checked again below for
	// what arrives while the deletion runs.
	seen := check.deletionInventory()
	if err := c.examine(ctx, b, check, seen); err != nil {
		return d, err
	}
	err := c.versions(ctx, b, func(files []b2File) error {
		for _, f := range files {
			if check.RequireCompletedUploads && f.Action == "start" {
				return errUploadInProgress
			}
			if err := check.file(f.Name, f.uploadedAt()); err != nil {
				return err
			}
			if err := seen.require(f.Name, f.ID); err != nil {
				return err
			}
		}
		for _, f := range files {
			err := c.call(ctx, "b2_delete_file_version", map[string]any{"fileName": f.Name, "fileId": f.ID}, nil)
			var refusal *APIError
			if errors.As(err, &refusal) && refusal.Code == "file_not_present" {
				continue // an earlier attempt deleted it
			}
			if err != nil {
				return err
			}
			d.Files++
			d.Bytes += int64(f.Length)
		}
		return nil
	})
	if err != nil {
		return d, err
	}
	if err := c.call(ctx, "b2_delete_bucket", map[string]any{"accountId": c.account, "bucketId": b.ID}, nil); err != nil {
		return d, err
	}
	d.Bucket = true
	return d, nil
}
