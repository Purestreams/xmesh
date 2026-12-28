package controller

import (
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Purestreams/xmesh/internal/auth"
)

type windowsTransport func(*http.Request) (*http.Response, error)

func (f windowsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWindowsRotation(t *testing.T) {
	s, _ := testServer(t, monitorFixture(time.Now()))
	s.cfg.ReleaseDir = t.TempDir()
	now := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	h := s.Handler()
	name, url := s.windowsName(), s.windowsURL()
	if !regexp.MustCompile("^[a-zA-Z]{24}[.]zip$").MatchString(name) || dashboardRequest(t, s).WindowsURL != url {
		t.Fatal(url)
	}
	for _, path := range []string{"/monitor", "/api/public/monitor"} {
		public := monitorRequest(s, path)
		if public.Code != 200 || strings.Contains(public.Body.String(), "/downloads/") || strings.Contains(public.Body.String(), name) || public.Header().Get("X-Windows-Zip") != "" {
			t.Fatal("download exposed on monitor", path)
		}
	}
	for _, path := range []string{"/", "/admin/dashboard", "/admin/grants"} {
		anon := monitorRequest(s, path)
		if anon.Code != http.StatusSeeOther || strings.Contains(anon.Body.String(), name) {
			t.Fatal("anonymous access to directory", path)
		}
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: auth.SignSession(s.cfg.adminSessionKey(), "admin", now.Add(time.Hour))})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if !regexp.MustCompile(`(?s)<section id="all-links"[^>]*>.*?id="windows-client"`).MatchString(w.Body.String()) || !strings.Contains(w.Body.String(), `href="`+url+`"`) || !strings.Contains(w.Body.String(), `data-copy="`+url+`"`) {
		t.Fatal("missing download controls")
	}
	now = now.Add(24*time.Hour - time.Nanosecond)
	if url != s.windowsURL() {
		t.Fatal("early rotation")
	}
	now = now.Add(time.Nanosecond)
	if url == s.windowsURL() {
		t.Fatal("missed rotation")
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest("GET", url, nil)
	h.ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
	const body = "PK-test"
	calls := 0
	s.releaseHTTPClient = &http.Client{Transport: windowsTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	req = httptest.NewRequest("GET", s.windowsURL(), nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 502 || calls != 1 {
		t.Fatal("bad checksum accepted", w.Code, calls)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	f, err := s.openWindows(req, digest)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	// Stand in for the verified official archive with a small local fixture.
	s.windows.digest = windowsDigest
	for _, method := range []string{"GET", "HEAD"} {
		anon := httptest.NewRecorder()
		h.ServeHTTP(anon, httptest.NewRequest(method, s.windowsURL(), nil))
		if anon.Code != http.StatusOK || anon.Header().Get("Content-Type") != "application/zip" || anon.Header().Get("Content-Length") != "7" || anon.Header().Get("Location") != "" || (method == "GET" && anon.Body.String() != body) || (method == "HEAD" && anon.Body.Len() != 0) {
			t.Fatal("anonymous download", method, anon.Code, anon.Header())
		}
	}
	s.windows.verified = nil // Simulate restart with an existing file.
	req.SetPathValue("name", s.windowsName())
	req.Header.Set("Range", "bytes=0-1")
	w = httptest.NewRecorder()
	s.serveWindows(w, req, digest)
	if calls != 2 || w.Code != 206 || w.Body.String() != "PK" || w.Header().Get("Content-Disposition") != `attachment; filename="`+s.windowsName()+`"` || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatal(calls, w.Code, w.Header())
	}
}

func TestWindowsOfficialZip(t *testing.T) {
	if os.Getenv("XMESH_TEST_WINDOWS_ZIP") != "1" {
		t.Skip("requires GitHub release download")
	}
	s, _ := testServer(t, nil)
	s.cfg.ReleaseDir = t.TempDir()
	s.logger = slog.Default()
	w := httptest.NewRecorder()
	req := httptest.NewRequest("HEAD", s.windowsURL(), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != 200 || w.Header().Get("Content-Length") == "" {
		t.Fatal(w.Code, w.Header())
	}
	t.Log(w.Header())
}
