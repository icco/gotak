package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestGetGameHandlerStatus(t *testing.T) {
	db := setupTestDB(t)
	dbMu.Lock()
	savedDB := dbConn
	dbConn = db
	dbMu.Unlock()
	t.Cleanup(func() {
		dbMu.Lock()
		dbConn = savedDB
		dbMu.Unlock()
	})

	user := createTestUser(t, db)
	slug, err := createGame(db, 5, user.ID, "human")
	if err != nil {
		t.Fatalf("createGame: %v", err)
	}
	corruptSlug, err := createGame(db, 5, user.ID, "human")
	if err != nil {
		t.Fatalf("createGame: %v", err)
	}
	corruptID, err := getGameID(db, corruptSlug)
	if err != nil {
		t.Fatalf("getGameID: %v", err)
	}
	if err := db.Where("game_id = ? AND key = ?", corruptID, "Size").Delete(&Tag{}).Error; err != nil {
		t.Fatalf("delete Size tag: %v", err)
	}

	r := chi.NewRouter()
	r.Get("/game/{slug}", getGameHandler)

	tests := []struct {
		name string
		slug string
		want int
	}{
		{"existing game", slug, http.StatusOK},
		{"unknown slug", "does-not-exist", http.StatusNotFound},
		{"game missing Size tag", corruptSlug, http.StatusInternalServerError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/game/"+tc.slug, nil))
			if w.Code != tc.want {
				t.Errorf("GET /game/%s = %d, want %d: %s", tc.slug, w.Code, tc.want, w.Body.String())
			}
		})
	}
}
