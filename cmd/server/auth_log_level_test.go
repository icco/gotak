package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.icco.me/gutil/logging"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestAuthMiddlewareLogsClientFailuresAsWarnings(t *testing.T) {
	t.Setenv("AUTH_JWT_SECRET", "test-secret")
	for name, header := range map[string]string{
		"missing":      "",
		"wrong scheme": "Basic alice",
		"malformed":    "Bearer not-a-jwt",
	} {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			ctx := logging.NewContext(context.Background(), zap.New(core).Sugar())
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/games", nil)
			if header != "" {
				req.Header.Set("Authorization", header)
			}
			w := httptest.NewRecorder()

			authMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("handler should not run")
			})).ServeHTTP(w, req)

			if w.Code != http.StatusUnauthorized {
				t.Errorf("expected 401, got %d", w.Code)
			}
			entries := logs.FilterMessage("authentication failed").All()
			if len(entries) != 1 {
				t.Fatalf("expected one log entry, got %d", len(entries))
			}
			if entries[0].Level != zapcore.WarnLevel {
				t.Errorf("expected warn level, got %s", entries[0].Level)
			}
		})
	}
}
