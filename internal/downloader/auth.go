package downloader

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// maxLogonHops bounds the manual redirect walk. The Python side loops
// forever; a cap keeps a misbehaving server (or a captive portal /
// proxy answering 302 to itself) from hanging the tool with no error
// and no watchdog — the logon client issues no body reads, so there is
// nothing else that would ever fire.
const maxLogonHops = 10

// Logon authenticates against Oracle Support, mirroring
// __logon_oracle_support. baseURL is UpdatesBaseURL in production and
// an httptest server URL in tests; loginPath is appended to it.
//
// Verbatim semantics: basic auth on every hop, manual redirect walking
// for 301/302/307 only, relative Location values resolved against the
// request URL (in production that is updates.oracle.com + location,
// exactly like the Python branch), cookies banked in the client jar on
// each hop. 401 means bad credentials; anything outside
// {401, 301, 302, 307, 200} is a SupportError. Redirects are capped at
// maxLogonHops.
func (c *Client) Logon(ctx context.Context, baseURL, username, password string) error {
	next := baseURL + loginPath
	for hop := 0; ; hop++ {
		if hop >= maxLogonHops {
			return NewSupportError(fmt.Sprintf("login exceeded %d redirects (aborting)", maxLogonHops))
		}
		req, err := newRequest(ctx, http.MethodGet, next)
		if err != nil {
			return err
		}
		req.SetBasicAuth(username, password)

		// The no-redirect client: each 301/302/307 hop is walked
		// manually below, exactly like allow_redirects=False.
		resp, err := c.noRedirect.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return NewSupportError("Status code 401")
		case http.StatusMovedPermanently,
			http.StatusFound,
			http.StatusTemporaryRedirect:
			rawLoc := resp.Header.Get("Location")
			if rawLoc == "" {
				return NewSupportError(fmt.Sprintf("redirect without Location from login: %d", resp.StatusCode))
			}
			loc, err := url.Parse(rawLoc)
			if err != nil {
				return NewSupportError(fmt.Sprintf("bad redirect Location %q: %s", rawLoc, err))
			}
			base, err := url.Parse(next)
			if err != nil {
				return err
			}
			next = base.ResolveReference(loc).String()
		case http.StatusOK:
			return nil
		default:
			return NewSupportError(fmt.Sprintf("Unexpected HTTP status code from login: %d", resp.StatusCode))
		}
	}
}
