package scope_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
)

func TestExtractMentionsSkipsCodeAndEmails(t *testing.T) {
	md := &tangled.MarkupMarkdown{
		Text: "Hey @thimble.example.com, check `not @inline.example.com` and ``double ` @multi.example.com `` and user@email.example.com.\n" +
			"```go\n// @fenced.example.com\n```\n" +
			"~~~md\n@tilde.example.com\n~~~\n" +
			"cc @alice.tangled.sh.",
		Mentions: []*tangled.MarkupMarkdown_Mentions_Elem{
			{
				MarkupMarkdown_MentionUser: &tangled.MarkupMarkdown_MentionUser{
					Handle: "thimble.example.com",
					Did:    "did:plc:bot",
				},
			},
		},
	}

	dids, handles := scope.ExtractMentions(md)
	if !reflect.DeepEqual(dids, []string{"did:plc:bot"}) {
		t.Fatalf("dids = %v, want [did:plc:bot]", dids)
	}
	wantHandles := []string{"thimble.example.com", "alice.tangled.sh"}
	if !reflect.DeepEqual(handles, wantHandles) {
		t.Fatalf("handles = %v, want %v", handles, wantHandles)
	}
}

func TestEvaluateThreeWayCollaboratorCheck(t *testing.T) {
	m := scope.NewMatcher(scope.Resolved{
		OwnerDIDs:       map[string]struct{}{"did:plc:owner": {}},
		MentionsEnabled: true,
		MentionDIDs:     map[string]struct{}{"did:plc:bot": {}},
		MentionScope:    config.MentionScopeConfigured,
		AllowedCallers:  config.CallersCollaborators,
	})

	// Out-of-scope mention must not ask for collaborator lookup.
	outOfScope := m.Evaluate(scope.EventFacts{
		Kind:          scope.EventComment,
		OwnerDID:      "did:plc:other",
		ActorDID:      "did:plc:caller",
		MentionedDIDs: []string{"did:plc:bot"},
	})
	if outOfScope.ShouldReview || outOfScope.NeedsCollaborator {
		t.Fatalf("out-of-scope mention = %+v, want skip without lookup", outOfScope)
	}

	// In-scope mention by non-owner with unknown collaborator status requests lookup.
	unknown := m.Evaluate(scope.EventFacts{
		Kind:          scope.EventComment,
		OwnerDID:      "did:plc:owner",
		ActorDID:      "did:plc:caller",
		MentionedDIDs: []string{"did:plc:bot"},
	})
	if unknown.ShouldReview || !unknown.NeedsCollaborator {
		t.Fatalf("unknown collaborator = %+v, want NeedsCollaborator=true", unknown)
	}

	// Once known false, deny without requesting another lookup.
	denied := m.Evaluate(scope.EventFacts{
		Kind:              scope.EventComment,
		OwnerDID:          "did:plc:owner",
		ActorDID:          "did:plc:caller",
		CollaboratorKnown: true,
		MentionedDIDs:     []string{"did:plc:bot"},
	})
	if denied.ShouldReview || denied.NeedsCollaborator {
		t.Fatalf("known non-collaborator = %+v, want denied without lookup", denied)
	}
}

type fakeResolver struct {
	accounts map[string]struct{ did, handle string }
	repos    map[string]scope.RepoMetadata
}

func (f fakeResolver) ResolveAccount(_ context.Context, raw string) (string, string, error) {
	if a, ok := f.accounts[raw]; ok {
		return a.did, a.handle, nil
	}
	return "", "", errors.New("unknown account")
}

func (f fakeResolver) GetRepoByName(_ context.Context, ownerDID, slug string) (scope.RepoMetadata, error) {
	if r, ok := f.repos[ownerDID+"/"+slug]; ok {
		return r, nil
	}
	return scope.RepoMetadata{}, errors.New("repo not found")
}

func TestResolveCanonicalizesAndReportsUnresolvedRepos(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Scope.Owners = []string{"did:plc:alice"}
	cfg.Scope.Repos = []string{"did:plc:alice/thimble", "did:plc:alice/missing", "did:plc:directrepo"}
	cfg.Mentions.Accounts = []string{"did:plc:bot"}

	res, err := scope.Resolve(context.Background(), cfg, fakeResolver{
		accounts: map[string]struct{ did, handle string }{
			"did:plc:bot": {did: "did:plc:bot", handle: "bot.example.com"},
		},
		repos: map[string]scope.RepoMetadata{
			"did:plc:alice/thimble": {RepoDID: "did:plc:repothimble", OwnerDID: "did:plc:alice", Slug: "thimble", Name: "thimble"},
		},
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if _, ok := res.Scope.OwnerDIDs["did:plc:alice"]; !ok {
		t.Fatalf("missing owner DID: %+v", res.Scope.OwnerDIDs)
	}
	if _, ok := res.Scope.MentionHandles["bot.example.com"]; !ok {
		t.Fatalf("missing resolved bot mention handle: %+v", res.Scope.MentionHandles)
	}
	if _, ok := res.Scope.RepoDIDs["did:plc:repothimble"]; !ok {
		t.Fatalf("missing resolved repo DID: %+v", res.Scope.RepoDIDs)
	}
	if _, ok := res.Scope.RepoDIDs["did:plc:directrepo"]; !ok {
		t.Fatalf("missing direct repo DID: %+v", res.Scope.RepoDIDs)
	}
	if len(res.ResolvedRepos) != 1 || res.ResolvedRepos[0].RepoDID != "did:plc:repothimble" {
		t.Fatalf("ResolvedRepos = %+v", res.ResolvedRepos)
	}
	if len(res.UnresolvedRepos) != 1 || res.UnresolvedRepos[0].Raw != "did:plc:alice/missing" {
		t.Fatalf("UnresolvedRepos = %+v", res.UnresolvedRepos)
	}
}

func TestResolveRejectsHandles(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"owners", func(c *config.Config) { c.Scope.Owners = []string{"alice.example.com"} }},
		{"authors", func(c *config.Config) { c.Scope.Authors = []string{"bob.example.com"} }},
		{"ignore_authors", func(c *config.Config) { c.Scope.IgnoreAuthors = []string{"spam.example.com"} }},
		{"allowlist", func(c *config.Config) { c.Mentions.Allowlist = []string{"alice.example.com"} }},
		{"mention accounts", func(c *config.Config) { c.Mentions.Accounts = []string{"@bot.example.com"} }},
		{"repos owner handle", func(c *config.Config) { c.Scope.Repos = []string{"alice.example.com/thimble"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(&cfg)
			if _, err := scope.Resolve(context.Background(), cfg, fakeResolver{}); err == nil {
				t.Fatalf("Resolve() succeeded for handle in %s, want error", tc.name)
			}
		})
	}
}
