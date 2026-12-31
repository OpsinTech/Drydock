package preview

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigAndPublicURL(t *testing.T) {
	t.Setenv("AGENTFLOW_PREVIEW_PUBLIC_URL", "http://preview.example/path?q=1")
	t.Setenv("AGENTFLOW_PREVIEW_MAX_FILES", "50001")
	t.Setenv("AGENTFLOW_PREVIEW_MAX_COMPRESSED", "bad")
	t.Setenv("AGENTFLOW_PREVIEW_MAX_EXPANDED", "1")
	t.Setenv("AGENTFLOW_PREVIEW_TTL", "15m")
	t.Setenv("AGENTFLOW_PREVIEW_FINALIZE_TIMEOUT", "12")
	t.Setenv("AGENTFLOW_PREVIEW_SESSION_TTL", "-1")
	cfg := LoadConfig()
	if cfg.PublicScheme != "http" || cfg.PublicHost != "preview.example" {
		t.Fatalf("public origin = %s://%s", cfg.PublicScheme, cfg.PublicHost)
	}
	if cfg.MaxFiles != DefaultMaxFiles || cfg.MaxCompressed != DefaultMaxCompressed {
		t.Fatalf("limits = %#v", cfg)
	}
	if cfg.DefaultRetention != 15*time.Minute || cfg.FinalizationTimeout != 12*time.Second || cfg.SessionTTL != DefaultSessionTTL {
		t.Fatalf("durations = %#v", cfg)
	}
	for _, raw := range []string{"", "ftp://host", "https://u:p@host", "://bad"} {
		if _, _, ok := SplitPublicURL(raw); ok {
			t.Fatalf("accepted URL %q", raw)
		}
	}
	if scheme, host, ok := SplitPublicURL("example.com"); !ok || scheme != "https" || host != "example.com" {
		t.Fatalf("implicit URL = %q %q %v", scheme, host, ok)
	}
}

func TestGatewayRewriteBranches(t *testing.T) {
	prefix := "/preview/token"
	html := `<html><head data-x="1"><meta name=referrer content=no-referrer></head><body>` +
		`<img src="/assets/a.png"><a href="/route">x</a><style>.a{background:url( '/img/a.png')}</style></body></html>`
	out := string(rewritePreviewHTML([]byte(html), prefix, "https://api.example/path", false))
	for _, want := range []string{`<base href="/preview/token/">`, `content="same-origin"`, `data-af-preview-backend`, `data-af-preview-history`, `/preview/token/assets/a.png`, `/preview/token/img/a.png`} {
		if !strings.Contains(out, want) {
			t.Fatalf("rewrite missing %q: %s", want, out)
		}
	}
	if got := injectBaseTag(`<base href="/">x`, prefix); got != `<base href="/">x` {
		t.Fatalf("existing base changed: %s", got)
	}
	if got := injectBaseTag("plain", ""); !strings.HasPrefix(got, `<base href="/">`) {
		t.Fatalf("base fallback = %s", got)
	}
	large := make([]byte, maxRewrittenHTML+1)
	if got := rewritePreviewHTML(large, prefix, "", false); len(got) != len(large) {
		t.Fatal("large HTML changed")
	}
	if got := rewriteCSSURLs(`url(//cdn/a) url("/already/a") url(/x)`, prefix); !strings.Contains(got, `url(/preview/token/x)`) || strings.Contains(got, `/preview/token//cdn`) {
		t.Fatalf("css = %s", got)
	}
	if got := rewriteJSRootURLs(`"/assets/a" '/api/x'`, prefix); !strings.Contains(got, `"/preview/token/assets/a"`) || strings.Contains(got, `/preview/token/api`) {
		t.Fatalf("js = %s", got)
	}
}

func TestGatewayNavigationHeadersAndCSP(t *testing.T) {
	s := &Service{cfg: Config{PublicHost: "public.example", FrameAncestors: "https://parent.example"}}
	token := strings.Repeat("a", tokenHexLen)
	tests := []struct {
		name string
		req  *http.Request
		ok   bool
	}{
		{"fetch metadata", httptest.NewRequest(http.MethodGet, "https://public.example/login?q=1", nil), true},
		{"bad mode", httptest.NewRequest(http.MethodGet, "https://public.example/login", nil), false},
		{"post fallback", httptest.NewRequest(http.MethodPost, "http://public.example/login", nil), false},
	}
	tests[0].req.Header.Set("Referer", "https://public.example/preview/"+token+"/index.html")
	tests[0].req.Header.Set("Sec-Fetch-Mode", "navigate")
	tests[0].req.Header.Set("Sec-Fetch-Site", "same-origin")
	tests[1].req.Header.Set("Referer", "https://public.example/preview/"+token+"/")
	tests[1].req.Header.Set("Sec-Fetch-Mode", "cors")
	tests[2].req.Header.Set("Referer", "http://public.example/preview/"+token+"/")
	for _, tc := range tests {
		target, ok := s.StrayNavigationTarget(tc.req)
		if ok != tc.ok {
			t.Fatalf("%s: target=%q ok=%v", tc.name, target, ok)
		}
	}
	rr := httptest.NewRecorder()
	s.writePreviewHeaders(rr, httptest.NewRequest(http.MethodGet, "https://public.example/preview/"+token+"/", nil), "app.abc.js", "https://api.example/a")
	if !strings.Contains(rr.Header().Get("Content-Security-Policy"), "https://api.example") || !strings.Contains(rr.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("headers = %#v", rr.Header())
	}
	if got := backendOrigin("file:///tmp/x"); got != "" {
		t.Fatalf("backend origin = %q", got)
	}
}

func TestPreviewCSPOnlyGrantsSameOriginOnIsolatedHost(t *testing.T) {
	s := &Service{cfg: Config{PublicHost: "preview.example", PlatformHost: "platform.example", FrameAncestors: "'self'"}}
	isolated := httptest.NewRequest(http.MethodGet, "https://preview.example/preview/"+strings.Repeat("a", tokenHexLen)+"/", nil)
	cspIsolated := s.previewCSP(isolated, "")
	if !strings.Contains(cspIsolated, " allow-same-origin") || !strings.Contains(cspIsolated, "frame-src 'none'") || !strings.Contains(cspIsolated, "object-src 'none'") {
		t.Fatalf("isolated CSP = %q", cspIsolated)
	}
	sameOrigin := httptest.NewRequest(http.MethodGet, "https://platform.example/preview/"+strings.Repeat("a", tokenHexLen)+"/", nil)
	cspSameOrigin := s.previewCSP(sameOrigin, "")
	if strings.Contains(cspSameOrigin, "allow-same-origin") || strings.Contains(cspSameOrigin, "connect-src 'self'") || strings.Contains(cspSameOrigin, "form-action 'self'") {
		t.Fatalf("same-origin CSP = %q", cspSameOrigin)
	}
	// Missing PlatformHost must fail closed even when the request host matches PublicHost.
	unconfigured := &Service{cfg: Config{PublicHost: "preview.example"}}
	if got := unconfigured.previewCSP(isolated, ""); strings.Contains(got, "allow-same-origin") || strings.Contains(got, "connect-src 'self'") || strings.Contains(got, "form-action 'self'") {
		t.Fatalf("unconfigured CSP must not grant allow-same-origin: %q", got)
	}
	// No Referer/Sec-Fetch-Site headers still must not grant same-origin without distinct hosts.
	newTab := httptest.NewRequest(http.MethodGet, "https://preview.example/preview/"+strings.Repeat("a", tokenHexLen)+"/", nil)
	newTab.Header.Set("Sec-Fetch-Site", "none")
	if got := (&Service{cfg: Config{PublicHost: "preview.example"}}).previewCSP(newTab, ""); strings.Contains(got, "allow-same-origin") {
		t.Fatalf("new-tab CSP must not grant allow-same-origin: %q", got)
	}
}
