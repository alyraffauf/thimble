package agent_test

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/agent"
	"pgregory.net/rapid"
)

func TestSessionContextAllowsTargetProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		owner := rapid.StringMatching(`[a-z0-9]{2,8}\.[a-z]{2,4}`).Draw(t, "owner")
		slug := rapid.StringMatching(`[a-z0-9-]{2,10}`).Draw(t, "slug")
		repoDID := "did:plc:" + rapid.StringMatching(`[a-z2-7]{24}`).Draw(t, "repoDID")
		rkey := rapid.StringMatching(`[a-z0-9]{6,13}`).Draw(t, "rkey")
		otherRepo := "did:plc:" + rapid.StringMatching(`[a-z2-7]{24}`).Draw(t, "otherRepo")
		otherRkey := rapid.StringMatching(`[a-z0-9]{6,13}`).Draw(t, "otherRkey")

		sc := agent.SessionContext{
			AllowedRepoDID: repoDID,
			AllowedRepos:   []string{owner + "/" + slug, repoDID},
			AllowedRkey:    rkey,
		}

		if err := sc.AllowsTarget(strings.ToUpper(owner+"/"+slug), rkey); err != nil {
			t.Fatalf("AllowsTarget(owner/slug) unexpected error: %v", err)
		}
		if err := sc.AllowsTarget(repoDID, rkey); err != nil {
			t.Fatalf("AllowsTarget(repoDID) unexpected error: %v", err)
		}
		if otherRepo != repoDID && !strings.EqualFold(otherRepo, owner+"/"+slug) {
			if err := sc.AllowsTarget(otherRepo, rkey); err == nil {
				t.Fatalf("AllowsTarget(%q, %q) succeeded, want error", otherRepo, rkey)
			}
		}
		if otherRkey != rkey {
			if err := sc.AllowsTarget(repoDID, otherRkey); err == nil {
				t.Fatalf("AllowsTarget(%q, %q) succeeded, want error", repoDID, otherRkey)
			}
		}
	})
}

func TestSessionContextAllowsRepoFailsClosedWhenUnscoped(t *testing.T) {
	var unscoped agent.SessionContext
	if err := unscoped.AllowsRepo("alice.example.com/widget"); err == nil {
		t.Fatal("AllowsRepo() succeeded with empty scope, want fail-closed error")
	}
	scoped := agent.SessionContext{
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget"},
	}
	if err := scoped.AllowsRepo("ALICE.EXAMPLE.COM/WIDGET"); err != nil {
		t.Fatalf("AllowsRepo(allowed handle) error = %v", err)
	}
	if err := scoped.AllowsRepo("did:plc:repo1"); err != nil {
		t.Fatalf("AllowsRepo(allowed DID) error = %v", err)
	}
	if err := scoped.AllowsRepo("other.example.com/repo"); err == nil {
		t.Fatal("AllowsRepo(other repo) succeeded, want error")
	}
}
