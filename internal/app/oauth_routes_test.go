package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wqfc09/unimi/core/core/face"
)

func TestRegisterOAuthHandlerIsDisabledByDefault(t *testing.T) {
	mux := face.NewMux(face.Client)
	if err := registerOAuthHandler(mux, nil); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("nil OAuth handler exposed endpoint: %d", recorder.Code)
	}
}

func TestRegisterOAuthHandlerMountsOnlyExplicitAPIRoutes(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux := face.NewMux(face.Client)
	if err := registerOAuthHandler(mux, handler); err != nil {
		t.Fatal(err)
	}
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		{http.MethodPost, "/oauth/token"},
		{http.MethodPost, "/oauth/revoke"},
	} {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(route.method, route.path, nil))
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("route %s %s not mounted: %d", route.method, route.path, recorder.Code)
		}
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("browser authorize route unexpectedly mounted: %d", recorder.Code)
	}
}
