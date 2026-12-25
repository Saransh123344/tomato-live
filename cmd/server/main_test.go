package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthz(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		h := newRouter(func(context.Context) error { return nil }, nil, nil, nil, nil, nil, nil, nil, nil, nil, t.TempDir(), "")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200", rec.Code)
		}
	})

	t.Run("degraded", func(t *testing.T) {
		h := newRouter(func(context.Context) error { return errors.New("db down") }, nil, nil, nil, nil, nil, nil, nil, nil, nil, t.TempDir(), "")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("got status %d, want 503", rec.Code)
		}
	})
}
