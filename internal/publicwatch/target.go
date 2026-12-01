// Package publicwatch defines what a registered HTTP watch may probe and report.
package publicwatch

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

func Validate(raw string) error {
	u, err := url.ParseRequestURI(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || strings.ContainsAny(raw, " \t\n\r\\") {
		return errors.New("the URL must start with https:// or http:// and name a host")
	}
	if u.User != nil || strings.ContainsAny(raw, "?#") {
		return errors.New("use a public watch path without user information, a query or a fragment")
	}
	if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("the watch port must be between 1 and 65535")
		}
	}
	return nil
}

var disabledRef = regexp.MustCompile(`^disabled-[a-f0-9]{32}$`)

// Ref returns an opaque removal handle for a registration made by an older
// release that can no longer be probed or shown.
func Ref(raw string) string {
	if Validate(raw) == nil || disabledRef.MatchString(raw) {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("disabled-%x", sum[:16])
}

const (
	Failed   = "the public watch request failed"
	TimedOut = "the public watch request timed out"
	Disabled = "this watch is disabled; remove its registration and add a public URL"
)

func Status(code int) string {
	return fmt.Sprintf("answered HTTP %d, want 200", code)
}

var statusMessage = regexp.MustCompile(`^answered HTTP [1-5][0-9]{2}, want 200$`)

// Message admits only diagnostics produced locally. In particular a stored
// probe error can quote a redirect destination or a server's status text.
func Message(s string) string {
	if s == Disabled || s == TimedOut || statusMessage.MatchString(s) {
		return s
	}
	return Failed
}
