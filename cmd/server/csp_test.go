package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	httpSwagger "github.com/swaggo/http-swagger/v2"
)

func TestContentSecurityPolicy(t *testing.T) {
	t.Setenv("AUTH_JWT_SECRET", "test-secret")
	h := buildRouter(routerOptions{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://gotak.app/", nil))
	got := rec.Header().Get("Content-Security-Policy")
	want := regexp.MustCompile(`^` + strings.ReplaceAll(regexp.QuoteMeta(csp), `\$NONCE`, `'nonce-[A-Za-z0-9+/=]+'`) + `$`)
	if !want.MatchString(got) {
		t.Errorf("/: Content-Security-Policy = %q, want %q", got, csp)
	}

	wantSwagger, err := swaggerCSP(httpSwagger.Handler(httpSwagger.URL(swaggerDocURL)))
	if err != nil {
		t.Fatalf("swaggerCSP: %v", err)
	}
	if !strings.Contains(wantSwagger, "script-src 'self' 'sha256-") {
		t.Errorf("swagger CSP missing script hash: %q", wantSwagger)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://gotak.app/swagger/index.html", nil))
	if got := rec.Header().Get("Content-Security-Policy"); got != wantSwagger {
		t.Errorf("/swagger/index.html: Content-Security-Policy = %q, want %q", got, wantSwagger)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://gotak.app"+swaggerDocURL, nil))
	var spec struct {
		Host string `json:"host"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode %s: %v", swaggerDocURL, err)
	}
	if spec.Host != "" {
		t.Errorf("%s host = %q, want empty so Try it out stays same-origin", swaggerDocURL, spec.Host)
	}
}
