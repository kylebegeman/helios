// Package httpclient holds the redirect policy for configured service endpoints.
package httpclient

import "net/http"

// StopAtEndpoint returns the provider's redirect response to the caller.
func StopAtEndpoint(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
