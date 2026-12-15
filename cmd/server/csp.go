package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
)

// csp covers the HTML pages; $NONCE is expanded per request by unrolled/secure.
const csp = "default-src 'none'; script-src 'self' $NONCE; style-src 'self' 'unsafe-inline'; img-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// swaggerDocURL is same-origin so the UI works on any host under connect-src 'self'.
const swaggerDocURL = "/swagger/doc.json"

var inlineScript = regexp.MustCompile(`(?s)<script>(.*?)</script>`)

// swaggerCSP allows the Swagger UI bundle plus the inline bootstrap script that
// http-swagger renders without a nonce hook, pinned by its hash.
func swaggerCSP(h http.Handler) (string, error) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/swagger/index.html", nil))
	if rec.Code != http.StatusOK {
		return "", fmt.Errorf("render swagger index: status %d", rec.Code)
	}
	matches := inlineScript.FindAllStringSubmatch(rec.Body.String(), -1)
	if len(matches) == 0 {
		return "", fmt.Errorf("no inline script in swagger index")
	}
	hashes := make([]string, 0, len(matches))
	for _, m := range matches {
		sum := sha256.Sum256([]byte(m[1]))
		hashes = append(hashes, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	}
	return "default-src 'none'; script-src 'self' " + strings.Join(hashes, " ") + "; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'", nil
}
