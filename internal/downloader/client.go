package downloader

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/url"
)

// UpdatesBaseURL is the production Oracle entry point. Library methods
// take it as a parameter so tests can pass an httptest URL instead.
const UpdatesBaseURL = "https://updates.oracle.com"

// loginPath mirrors the Python login request target.
const loginPath = "/Orion/Services/download"

// Client is the authed Oracle HTTP client. It mirrors the Python
// requests usage: a shared cookie jar, the mandatory Wget User-Agent on
// every request, and split redirect handling — downloads follow
// redirects (plain requests.get), while Logon walks each hop manually
// (allow_redirects=False) on a dedicated no-redirect client sharing the
// same jar.
type Client struct {
	http       *http.Client
	noRedirect *http.Client
}

// refuseRedirects is the CheckRedirect policy for the logon client.
func refuseRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewClient builds a Client with its own cookie jar.
//
// Timeout model (mirroring requests timeout=30 semantics: connect + idle
// between bytes, never a total deadline): no Client.Timeout — a total
// deadline would kill slow large files. Response headers must arrive
// within requestTimeout (the connect phase); stalled bodies are caught
// by the per-chunk idle watchdog in the download loops.
func NewClient() *Client {
	jar, _ := cookiejar.New(nil)
	transport := &http.Transport{
		ResponseHeaderTimeout: requestTimeout,
	}
	return &Client{
		http: &http.Client{
			Jar:       jar,
			Transport: transport,
		},
		noRedirect: &http.Client{
			CheckRedirect: refuseRedirects,
			Jar:           jar,
			Transport:     transport,
		},
	}
}

// newRequest builds a request carrying the mandatory User-Agent.
func newRequest(ctx context.Context, method, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	return req, nil
}

// Cookies returns the jar cookies for rawURL (used by tests to assert
// the logon actually banked session cookies).
func (c *Client) Cookies(rawURL string) []*http.Cookie {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	return c.http.Jar.Cookies(u)
}
