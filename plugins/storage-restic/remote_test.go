package restic

import (
	"github.com/wqfc09/unimi/core/contract/errs"
	"testing"
	"time"
)

func TestOAuthAccessExpiryAndFreshness(t *testing.T) {
	now := time.Unix(1000, 0)
	access := OAuthAccess{ExpiresAt: 1100}
	if err := access.Validate(now); err != nil {
		t.Fatal(err)
	}
	if !access.Fresh(now, 30*time.Second) || access.Fresh(now, 100*time.Second) {
		t.Fatal("freshness boundary incorrect")
	}
	if err := (OAuthAccess{ExpiresAt: 1000}).Validate(now); errs.Normalize(err).Reason != "oauth_access_expired" {
		t.Fatalf("expiry=%v", err)
	}
	if err := (OAuthAccess{}).Validate(now); errs.Normalize(err).Reason != "oauth_access_expiry_invalid" {
		t.Fatalf("zero expiry=%v", err)
	}
}
