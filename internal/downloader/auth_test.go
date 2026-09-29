package downloader

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// loginFixture serves a scripted Oracle-like login chain. hops maps
// paths to (status, location, setCookie); it also records the
// User-Agent and Authorization headers seen on the first request.
type loginFixture struct {
	hops    map[string][3]string
	gotUA   string
	gotAuth string
}

func (f *loginFixture) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	first := true
	return func(w http.ResponseWriter, r *http.Request) {
		if first {
			f.gotUA = r.Header.Get("User-Agent")
			f.gotAuth = r.Header.Get("Authorization")
			first = false
		}
		hop, ok := f.hops[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if hop[2] != "" {
			w.Header().Set("Set-Cookie", hop[2])
		}
		if hop[1] != "" {
			w.Header().Set("Location", hop[1])
		}
		w.WriteHeader(parseStatus(t, hop[0]))
	}
}

func parseStatus(t *testing.T, s string) int {
	t.Helper()
	switch s {
	case "302":
		return http.StatusFound
	case "301":
		return http.StatusMovedPermanently
	case "307":
		return http.StatusTemporaryRedirect
	case "200":
		return http.StatusOK
	case "401":
		return http.StatusUnauthorized
	case "500":
		return http.StatusInternalServerError
	}
	t.Fatalf("bad fixture status %q", s)
	return 0
}

func TestLogonRedirectChain(t *testing.T) {
	fx := &loginFixture{hops: map[string][3]string{
		"/Orion/Services/download": {"302", "/hop2", "a=1; Path=/"},
		"/hop2":                    {"307", "/final", "b=2; Path=/"},
		"/final":                   {"200", "", "c=3; Path=/"},
	}}
	srv := httptest.NewServer(fx.handler(t))
	defer srv.Close()

	c := NewClient()
	if err := c.Logon(context.Background(), srv.URL, "u", "p"); err != nil {
		t.Fatalf("Logon: %v", err)
	}
	if fx.gotUA != userAgent {
		t.Errorf("User-Agent = %q, want %q", fx.gotUA, userAgent)
	}
	if !strings.HasPrefix(fx.gotAuth, "Basic ") {
		t.Errorf("first request missing basic auth: %q", fx.gotAuth)
	}
	cookies := c.Cookies(srv.URL)
	names := map[string]bool{}
	for _, ck := range cookies {
		names[ck.Name] = true
	}
	for _, want := range []string{"a", "b", "c"} {
		if !names[want] {
			t.Errorf("jar missing cookie %q (have %v)", want, names)
		}
	}
}

func TestLogonAbsoluteRedirect(t *testing.T) {
	var srv *httptest.Server
	fx := &loginFixture{hops: map[string][3]string{
		"/Orion/Services/download": {"302", "", "a=1; Path=/"},
		"/elsewhere":               {"200", "", ""},
	}}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Orion/Services/download" {
			w.Header().Set("Location", srv.URL+"/elsewhere")
			w.WriteHeader(http.StatusFound)
			return
		}
		fx.handler(t)(w, r)
	}))
	defer srv.Close()

	if err := NewClient().Logon(context.Background(), srv.URL, "u", "p"); err != nil {
		t.Fatalf("absolute redirect Logon: %v", err)
	}
}

func TestLogonUnauthorized(t *testing.T) {
	fx := &loginFixture{hops: map[string][3]string{
		"/Orion/Services/download": {"401", "", ""},
	}}
	srv := httptest.NewServer(fx.handler(t))
	defer srv.Close()

	err := NewClient().Logon(context.Background(), srv.URL, "bad", "creds")
	var sup *SupportError
	if !errors.As(err, &sup) {
		t.Fatalf("want *SupportError, got %T (%v)", err, err)
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error %q should mention 401", err.Error())
	}
}

func TestLogonUnexpectedStatus(t *testing.T) {
	fx := &loginFixture{hops: map[string][3]string{
		"/Orion/Services/download": {"500", "", ""},
	}}
	srv := httptest.NewServer(fx.handler(t))
	defer srv.Close()

	err := NewClient().Logon(context.Background(), srv.URL, "u", "p")
	var sup *SupportError
	if !errors.As(err, &sup) || !strings.Contains(err.Error(), "Unexpected HTTP status code from login: 500") {
		t.Errorf("want unexpected-status SupportError, got %T (%v)", err, err)
	}
}

// TestLogonRedirectLoopCap guards the maxLogonHops bound: a server
// that redirects to itself must fail with a SupportError instead of
// hanging forever (the logon client never reads a body, so the idle
// watchdog would never fire).
func TestLogonRedirectLoopCap(t *testing.T) {
	var seen atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		// Always bounce back to /Orion/Services/download.
		w.Header().Set("Location", "/Orion/Services/download")
		w.WriteHeader(http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	err := NewClient().Logon(context.Background(), srv.URL, "u", "p")
	var sup *SupportError
	if !errors.As(err, &sup) || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("want redirect-cap SupportError, got %T (%v)", err, err)
	}
	if got := seen.Load(); got > maxLogonHops+1 {
		t.Errorf("server saw %d requests, want <= %d", got, maxLogonHops+1)
	}
}

func TestNewDefaultsSequential(t *testing.T) {
	for _, n := range []int{0, -3} {
		d := New("u", "p", nil, "/t", n)
		if d.maxWorkers != 1 || d.segmentsPerFile() != 1 {
			t.Errorf("maxWorkers=%d: got workers=%d segments=%d, want 1/1",
				n, d.maxWorkers, d.segmentsPerFile())
		}
	}
	d := New("u", "p", nil, "/t", 8)
	if d.segmentsPerFile() != maxSegmentsPerFile {
		t.Errorf("segments cap: got %d, want %d", d.segmentsPerFile(), maxSegmentsPerFile)
	}
}
