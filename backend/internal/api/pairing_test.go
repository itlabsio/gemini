package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/itlabsio/gemini/backend/internal/config"
)

func TestInitPairingRequiresHTTPS(t *testing.T) {
	s := &Server{d: Deps{Cfg: &config.Config{Role: config.RoleTarget, PublicURL: "https://dr.example.com"}}}
	for _, u := range []string{"http://source.example.com", "source.example.com", "ftp://x"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/pairing/init",
			strings.NewReader(`{"source_url":"`+u+`","code":"abc"}`))
		s.initPairing(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("initPairing(%q) = %d, want 400", u, rec.Code)
		}
	}
}

func TestExchangeWithSourceHidesRawBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/pairing/exchange":
			writeError(w, http.StatusUnauthorized, "invalid or expired pairing code")
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<html>internal secret page</html>"))
		}
	}))
	defer srv.Close()

	_, err := exchangeWithSource(t.Context(), srv.URL+"/json", pairingExchangeRequest{})
	if err == nil || err.Error() != "source returned 401: invalid or expired pairing code" {
		t.Fatalf("json error: got %v", err)
	}
	_, err = exchangeWithSource(t.Context(), srv.URL+"/html", pairingExchangeRequest{})
	if err == nil || err.Error() != "source returned 403" {
		t.Fatalf("html error: got %v", err)
	}
}
