// Package objectstore is the little of an object store's own API Helios
// needs beside restic: list the account's buckets, add up what a bucket
// holds, and delete a bucket with every file version in it. restic does
// none of the three. It speaks Backblaze B2's native API and S3.
package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/kylebegeman/helios/internal/httpclient"
)

// Bucket is one bucket in the account.
type Bucket struct {
	Name string
	// ID is the store's own identifier, where it has one.
	ID string
}

// Usage is what a bucket holds, counting every version of every file: the
// bytes the store bills for.
type Usage struct {
	Bytes int64
	Files int64
	// LastWrite is the newest upload in the bucket; zero when it is empty.
	LastWrite time.Time
}

// Deleted is how far a bucket's deletion got.
type Deleted struct {
	Files int64
	Bytes int64
	// Bucket is true once the bucket itself is gone.
	Bucket bool
}

// ErrWrittenSince means a bucket holds a file uploaded after the time its
// deletion was allowed from. Someone still writes to it, so nothing more is
// deleted.
var ErrWrittenSince = errors.New("the bucket was written to after it was given up")

// ErrUnverifiedUploads means cleanup cannot establish that the bucket is
// free of unfinished uploads. A completed snapshot receipt cannot identify
// the writer of an unfinished upload at the same key.
var ErrUnverifiedUploads = errors.New("cannot verify ownership of unfinished uploads")

var errUploadInProgress = fmt.Errorf("%w: an upload is still in progress", ErrUnverifiedUploads)

// Check is what a bucket's contents must pass before any of it is deleted.
// Every part is optional.
type Check struct {
	// RequireCompletedUploads requires a complete inventory of unfinished
	// uploads and refuses any that remain. Use it when only completed
	// captures can establish ownership.
	RequireCompletedUploads bool
	// NotWrittenSince refuses, with ErrWrittenSince, a bucket that holds a
	// file uploaded after it. Zero skips the check.
	NotWrittenSince time.Time
	// Key is called with the name of every file version and unfinished
	// upload admitted by this check while the whole bucket is read, and again with
	// the names of each page of file versions before that page is deleted.
	// An error refuses the bucket and is returned as it is.
	Key func(key string) error
	// Whole is called once, after the whole bucket was read and before
	// anything is deleted. An error refuses the bucket and is returned as
	// it is.
	Whole func() error
}

func (c Check) guarded() bool {
	return c.RequireCompletedUploads || !c.NotWrittenSince.IsZero() || c.Key != nil || c.Whole != nil
}

// A version ID is scoped to its key. Keep the identities from this
// deletion's checked inventory until the last deletion page is read.
type versionIdentity struct{ key, id string }

type inspectedVersions map[versionIdentity]bool

func (c Check) deletionInventory() inspectedVersions {
	if !c.guarded() {
		return nil
	}
	return make(inspectedVersions)
}

func (seen inspectedVersions) record(key, id string) {
	if seen != nil {
		seen[versionIdentity{key, id}] = true
	}
}

func (seen inspectedVersions) require(key, id string) error {
	if seen != nil && !seen[versionIdentity{key, id}] {
		return errors.New("a new file version appeared after the bucket was inspected")
	}
	return nil
}

func (c Check) written(key string, at time.Time) error {
	if c.NotWrittenSince.IsZero() {
		return nil
	}
	if at.IsZero() {
		return errors.New("cannot verify the upload time of a listed file")
	}
	if at.After(c.NotWrittenSince) {
		return fmt.Errorf("%w: %s on %s", ErrWrittenSince, key, at.UTC().Format(time.RFC3339))
	}
	return nil
}

// file checks one file version or unfinished upload.
func (c Check) file(key string, at time.Time) error {
	if err := c.written(key, at); err != nil {
		return err
	}
	if c.Key != nil {
		return c.Key(key)
	}
	return nil
}

func (c Check) whole() error {
	if c.Whole != nil {
		return c.Whole()
	}
	return nil
}

// ErrNoBucket means the account holds no bucket of that name.
var ErrNoBucket = errors.New("no such bucket")

// Store is one account in an object store.
type Store interface {
	// Account identifies the account the credentials reach, so a record
	// made against one account is never applied to another.
	Account(ctx context.Context) (string, error)
	// Buckets lists every bucket the credentials can see.
	Buckets(ctx context.Context) ([]Bucket, error)
	// Usage adds up every file version in a bucket.
	Usage(ctx context.Context, b Bucket) (Usage, error)
	// Examine reads the whole bucket and reports whether its contents pass
	// the check, as DeleteBucket would find before deleting. It changes
	// nothing.
	Examine(ctx context.Context, b Bucket, check Check) error
	// DeleteBucket deletes every file version and unfinished upload in a
	// bucket, then the bucket. It reads the whole bucket first and deletes
	// nothing when the contents do not pass the check. With a guard, a
	// deletion page may only remove the versions in that call's inventory.
	// A retry takes a fresh inventory of everything that remains.
	// Unfinished uploads that are listed apart from the files are cancelled
	// first; then the files are deleted in the order of their names, so
	// what a deletion that stopped leaves behind is the end of that order.
	DeleteBucket(ctx context.Context, b Bucket, check Check) (Deleted, error)
}

// Config is how to reach a store, as the storage integration holds it.
type Config struct {
	// Kind is "s3", or anything else for Backblaze B2.
	Kind string
	// Endpoint is the S3 endpoint. B2 needs none.
	Endpoint string
	KeyID    string
	Key      string
}

// New returns the store a storage integration points at.
func New(c Config) (Store, error) {
	if c.KeyID == "" || c.Key == "" {
		return nil, errors.New("storage credentials are not set")
	}
	if c.Kind == "s3" {
		return newS3(c)
	}
	return &b2{keyID: c.KeyID, key: c.Key, authURL: b2AuthURL, http: newHTTP(), wait: backoff}, nil
}

// requestTimeout bounds one request. A listing page or a delete is small;
// a store that takes longer than this is not answering.
const requestTimeout = 60 * time.Second

// responseLimit bounds a response body. A listing page of a thousand files
// is well under a megabyte.
const responseLimit = 32 << 20

// maxEmptyPages is how many pages in a row a listing may hold nothing and
// still say there is more.
const maxEmptyPages = 16

// markers holds the markers of a listing to the order of its names. A page
// says where the next one carries on: after a name and, among the entries
// of that name, after an id. The names come in order, so each marker must
// lie after the one before it.
type markers struct {
	key  string
	seen map[string]bool
}

// passed takes the marker a page named and reports whether the listing has
// been there already.
func (m *markers) passed(key, id string) bool {
	switch {
	case m.seen == nil || key > m.key:
		m.key, m.seen = key, map[string]bool{}
	case key < m.key || m.seen[id]:
		return true
	}
	m.seen[id] = true
	return false
}

// attempts is how often one request is tried when the store says it is
// busy. Backblaze answers 503 as a matter of course and expects a retry.
const attempts = 4

func newHTTP() *http.Client {
	return &http.Client{Timeout: requestTimeout, CheckRedirect: httpclient.StopAtEndpoint}
}

// backoff waits before the nth retry, or returns early with ctx's error.
func backoff(ctx context.Context, n int) error {
	t := time.NewTimer(time.Duration(1<<n) * time.Second)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryable reports whether a status means "try again", not "no".
func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500
}

func readBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if err != nil {
		return nil, storageTransportError(err)
	}
	if len(body) > responseLimit {
		return nil, fmt.Errorf("response is larger than %d bytes", responseLimit)
	}
	return body, nil
}

// Transport errors can include headers from the response or the request URL.
func storageTransportError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New("could not complete the storage request")
}

// APIError is a refusal from the store.
type APIError struct {
	Status int
	Code   string
}

// Unrecognized codes and free-form messages may contain private request data.
// Keep the classifications used for retries, idempotent deletes and diagnostics.
func newAPIError(status int, code string) *APIError {
	e := &APIError{Status: status}
	switch code {
	case "access_denied", "bad_auth_token", "bad_bucket_id", "bad_request",
		"cannot_delete_non_empty_bucket", "expired_auth_token", "file_not_present",
		"service_unavailable", "unauthorized",
		"AccessDenied", "AuthorizationHeaderMalformed", "BucketNotEmpty",
		"ExpiredToken", "InvalidAccessKeyId", "NoSuchBucket", "NoSuchKey", "NoSuchUpload",
		"NoSuchVersion", "NotImplemented", "SignatureDoesNotMatch", "SlowDown":
		e.Code = code
	}
	return e
}

func (e *APIError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("storage answered HTTP %d", e.Status)
	}
	return fmt.Sprintf("storage answered HTTP %d %s", e.Status, e.Code)
}
