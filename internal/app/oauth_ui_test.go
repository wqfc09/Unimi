package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOAuthUIShowsMVPPageStatesWithoutClaimingAuthorization(t *testing.T) {
	h := oauthUIHandler()
	for _, path := range []string{"/oauth", "/oauth/authorize", "/oauth/clients"} {
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "尚未") {
			t.Fatalf("path=%s status=%d body=%s", path, recorder.Code, recorder.Body.String())
		}
	}
}

func TestOAuthUIDoesNotPretendConsentSucceeded(t *testing.T) {
	recorder := httptest.NewRecorder()
	oauthUIHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/oauth/authorize", nil))
	if recorder.Code != http.StatusNotImplemented || !strings.Contains(recorder.Body.String(), "oauth_authorization_server_not_ready") {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}
