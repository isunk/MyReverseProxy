package route

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newOverrideUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "real-body")
	}))
	t.Cleanup(up.Close)
	return up
}

// 有 upstream + status/body：真实响应被整体覆写为指定状态码与响应体。
func TestProxyOverrideStatusAndBody(t *testing.T) {
	up := newOverrideUpstream(t)
	target, err := ParseTarget(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	r := &Route{Prefix: "/", Target: target, Status: 418, Body: "override"}
	h := r.buildHandler(&http.Transport{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != 418 {
		t.Fatalf("code = %d, want 418", rec.Code)
	}
	if rec.Body.String() != "override" {
		t.Fatalf("body = %q, want override", rec.Body.String())
	}
}

// 有 upstream + 仅 status：覆写状态码，响应体保留真实响应。
func TestProxyOverrideStatusOnly(t *testing.T) {
	up := newOverrideUpstream(t)
	target, _ := ParseTarget(up.URL)
	r := &Route{Prefix: "/", Target: target, Status: 503}
	h := r.buildHandler(&http.Transport{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != 503 {
		t.Fatalf("code = %d, want 503", rec.Code)
	}
	if rec.Body.String() != "real-body" {
		t.Fatalf("body = %q, want real-body", rec.Body.String())
	}
}

// 有 upstream + 仅 body：覆写响应体，状态码保留真实响应(200)。
func TestProxyOverrideBodyOnly(t *testing.T) {
	up := newOverrideUpstream(t)
	target, _ := ParseTarget(up.URL)
	r := &Route{Prefix: "/", Target: target, Body: "override"}
	h := r.buildHandler(&http.Transport{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != 200 {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "override" {
		t.Fatalf("body = %q, want override", rec.Body.String())
	}
}

// 无 upstream：status/body 直接作为响应。
func TestNoUpstreamStatusBody(t *testing.T) {
	r := &Route{Prefix: "/", Status: 404, Body: "nope"}
	h := r.buildHandler(nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 404 || rec.Body.String() != "nope" {
		t.Fatalf("code=%d body=%q, want 404/nope", rec.Code, rec.Body.String())
	}
}
