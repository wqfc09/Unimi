package oauth

import (
	"context"
	"testing"
	"time"
)

func TestGeminiRegistrationReview(t *testing.T) {
	template := Client{ID: "gemini", AllowRegistration: true}
	const callback = "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-fixture-unimi"
	for _, other := range []string{callback, callback + "-other", "https://example.org/r/user_bound_custom-mcp-fixture-unimi"} {
		if matchesRegistration(template, []string{callback, other}) {
			t.Fatalf("unexpected callback admitted: %s", other)
		}
	}

	now := time.Now()
	s := PersistentServer{cfg: ServerConfig{Now: func() time.Time { return now }}, pending: make(map[string]pendingRegistration)}
	client := Client{ID: "pending", RedirectURIs: []string{callback}}
	if !s.queueRegistration(client) {
		t.Fatal("registration not queued")
	}
	if err := s.ReviewRegistration(context.Background(), client.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.ReviewRegistration(context.Background(), client.ID, true); err == nil {
		t.Fatal("rejected registration still available")
	}
	if !s.queueRegistration(client) {
		t.Fatal("second registration not queued")
	}
	now = now.Add(10 * time.Minute)
	if err := s.ReviewRegistration(context.Background(), client.ID, true); err == nil {
		t.Fatal("expired registration still available")
	}
}
