package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestJWTAndRoleMiddleware(t *testing.T) {
	mgr := NewJWTManager("test-secret-key")

	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(mgr.Authenticate)
		r.With(RequireRoles(RoleRestaurant)).Get("/kitchen", func(w http.ResponseWriter, r *http.Request) {
			WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		})
		r.With(RequireSelfRider).Post("/riders/{id}/ping", func(w http.ResponseWriter, r *http.Request) {
			WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		})
	})

	// 1. Missing token -> 401 with standard error envelope
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kitchen", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", rec.Code)
	}
	var errResp ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Error.Code != "UNAUTHORIZED" {
		t.Fatalf("unexpected error envelope: %s", rec.Body.String())
	}

	// 2. Wrong role -> 403
	custTok, _ := mgr.Sign("cst_1", RoleCustomer, "c@test.local")
	req := httptest.NewRequest(http.MethodGet, "/kitchen", nil)
	req.Header.Set("Authorization", "Bearer "+custTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", rec.Code)
	}

	// 3. Matching role -> 200
	restTok, _ := mgr.Sign("rst_1", RoleRestaurant, "r@test.local")
	req = httptest.NewRequest(http.MethodGet, "/kitchen", nil)
	req.Header.Set("Authorization", "Bearer "+restTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", rec.Code)
	}

	// 4. Rider acting on another rider's id -> 403; own id -> 200
	riderTok, _ := mgr.Sign("rdr_1", RoleRider, "d@test.local")
	req = httptest.NewRequest(http.MethodPost, "/riders/rdr_2/ping", nil)
	req.Header.Set("Authorization", "Bearer "+riderTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-rider got %d, want 403", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/riders/rdr_1/ping", nil)
	req.Header.Set("Authorization", "Bearer "+riderTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("self-rider got %d, want 200", rec.Code)
	}
}

func TestEvalActorsDisabledReturns404(t *testing.T) {
	h := NewHandler(nil, nil, NewJWTManager("secret"), false)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/eval/actors", strings.NewReader(`{"riders":1}`))
	h.EvalActors(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", rec.Code)
	}
}
