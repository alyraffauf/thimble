package scope

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"pgregory.net/rapid"
)

// --- Shared small universe for rich set intersections ---

var (
	universeDIDs = []string{
		"did:plc:owner1aaaaaaaaaaaaaaaaaa",
		"did:plc:owner2aaaaaaaaaaaaaaaaaa",
		"did:plc:repo1aaaaaaaaaaaaaaaaaaa",
		"did:plc:actor1aaaaaaaaaaaaaaaaaa",
		"did:plc:actor2aaaaaaaaaaaaaaaaaa",
		"did:plc:bot1aaaaaaaaaaaaaaaaaaaa",
		"did:plc:bot2aaaaaaaaaaaaaaaaaaaa",
	}
	universeSlugs   = []string{"thimble", "App", "my-repo"}
	universeHandles = []string{"thimble.bsky.social", "bot.tangled.org", "alice.bsky.social"}
)

func genDIDSet(t *rapid.T, name string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, did := range universeDIDs {
		if rapid.Bool().Draw(t, name+"_"+did[8:14]) {
			set[did] = struct{}{}
		}
	}
	return set
}

func genResolved(t *rapid.T) Resolved {
	repoOwnerSlugs := make(map[string]struct{})
	for _, owner := range universeDIDs[:2] {
		for _, slug := range universeSlugs {
			if rapid.Bool().Draw(t, "ros_"+owner[8:14]+"_"+slug) {
				repoOwnerSlugs[owner+"/"+strings.ToLower(slug)] = struct{}{}
			}
		}
	}
	mentionHandles := make(map[string]struct{})
	for _, h := range universeHandles {
		if rapid.Bool().Draw(t, "mh_"+h) {
			mentionHandles[strings.ToLower(h)] = struct{}{}
		}
	}
	return Resolved{
		OwnerDIDs:        genDIDSet(t, "owners"),
		RepoDIDs:         genDIDSet(t, "repos"),
		RepoOwnerSlugs:   repoOwnerSlugs,
		AuthorDIDs:       genDIDSet(t, "authors"),
		IgnoreAuthorDIDs: genDIDSet(t, "ignore"),
		OnNewPR:          rapid.Bool().Draw(t, "on_new_pr"),
		OnNewPatch:       rapid.Bool().Draw(t, "on_new_patch"),
		MentionsEnabled:  rapid.Bool().Draw(t, "mentions_enabled"),
		MentionDIDs:      genDIDSet(t, "mention_dids"),
		MentionHandles:   mentionHandles,
		MentionScope: rapid.SampledFrom([]string{
			config.MentionScopeAny,
			config.MentionScopeConfigured,
			config.MentionScopeOwners,
			config.MentionScopeRepos,
			"",
			"unknown_scope",
		}).Draw(t, "mention_scope"),
		AllowedCallers: rapid.SampledFrom([]string{
			config.CallersAnyone,
			config.CallersAllowlist,
			config.CallersCollaborators,
			"",
			"unknown_callers",
		}).Draw(t, "allowed_callers"),
		AllowlistDIDs: genDIDSet(t, "allowlist"),
	}
}

func genOptionalDID(t *rapid.T, name string) string {
	choices := append([]string{""}, universeDIDs...)
	return rapid.SampledFrom(choices).Draw(t, name)
}

func genEventFacts(t *rapid.T) EventFacts {
	slug := rapid.SampledFrom(append([]string{"", "THIMBLE", "  App  "}, universeSlugs...)).Draw(t, "repo_slug")
	mentionedDIDs := rapid.SliceOfN(rapid.SampledFrom(append([]string{""}, universeDIDs...)), 0, 3).Draw(t, "mentioned_dids")
	mentionedHandles := rapid.SliceOfN(rapid.SampledFrom([]string{
		"", "thimble.bsky.social", "@THIMBLE.BSKY.SOCIAL", "  @Bot.Tangled.Org ", "alice.bsky.social",
	}), 0, 3).Draw(t, "mentioned_handles")

	return EventFacts{
		Kind: rapid.SampledFrom([]EventKind{
			EventNewPR, EventNewPatch, EventComment, EventKind("mystery"),
		}).Draw(t, "kind"),
		RepoDID:             genOptionalDID(t, "repo_did"),
		OwnerDID:            genOptionalDID(t, "owner_did"),
		RepoSlug:            slug,
		PRAuthorDID:         genOptionalDID(t, "pr_author_did"),
		ActorDID:            genOptionalDID(t, "actor_did"),
		ActorIsCollaborator: rapid.Bool().Draw(t, "actor_is_collab"),
		CollaboratorKnown:   rapid.Bool().Draw(t, "collab_known"),
		MentionedDIDs:       mentionedDIDs,
		MentionedHandles:    mentionedHandles,
	}
}

// --- Independent reference oracle for Matcher.Evaluate ---

type oracleDecision struct {
	shouldReview bool
	needsCollab  bool
	trigger      TriggerKind
}

func oracleHas(set map[string]struct{}, k string) bool {
	if k == "" {
		return false
	}
	_, ok := set[k]
	return ok
}

func oracleEvaluate(cfg Resolved, f EventFacts) oracleDecision {
	if oracleHas(cfg.IgnoreAuthorDIDs, f.ActorDID) {
		return oracleDecision{}
	}

	matchesOwner := oracleHas(cfg.OwnerDIDs, f.OwnerDID)
	matchesRepo := oracleHas(cfg.RepoDIDs, f.RepoDID) ||
		(f.OwnerDID != "" && f.RepoSlug != "" && oracleHas(cfg.RepoOwnerSlugs, f.OwnerDID+"/"+strings.ToLower(strings.TrimSpace(f.RepoSlug))))
	matchesAuthor := oracleHas(cfg.AuthorDIDs, f.PRAuthorDID)
	matchesAuto := matchesRepo || matchesOwner || matchesAuthor

	evalMention := func() oracleDecision {
		if !cfg.MentionsEnabled {
			return oracleDecision{}
		}
		hasMention := false
		for _, d := range f.MentionedDIDs {
			if _, ok := cfg.MentionDIDs[d]; ok {
				hasMention = true
				break
			}
		}
		if !hasMention {
			for _, h := range f.MentionedHandles {
				nh := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "@"))
				if _, ok := cfg.MentionHandles[nh]; ok {
					hasMention = true
					break
				}
			}
		}
		if !hasMention {
			return oracleDecision{}
		}
		var inScope bool
		switch cfg.MentionScope {
		case config.MentionScopeAny:
			inScope = true
		case config.MentionScopeOwners:
			inScope = matchesOwner
		case config.MentionScopeRepos:
			inScope = matchesRepo
		case config.MentionScopeConfigured, "":
			inScope = matchesAuto
		default:
			inScope = false
		}
		if !inScope {
			return oracleDecision{}
		}
		switch cfg.AllowedCallers {
		case config.CallersAnyone:
			return oracleDecision{shouldReview: true, trigger: TriggerMention}
		case config.CallersAllowlist:
			if oracleHas(cfg.AllowlistDIDs, f.ActorDID) {
				return oracleDecision{shouldReview: true, trigger: TriggerMention}
			}
			return oracleDecision{}
		case config.CallersCollaborators, "":
			if f.ActorDID == "" {
				return oracleDecision{}
			}
			if f.ActorDID == f.OwnerDID || oracleHas(cfg.AllowlistDIDs, f.ActorDID) || f.ActorIsCollaborator {
				return oracleDecision{shouldReview: true, trigger: TriggerMention}
			}
			if f.CollaboratorKnown {
				return oracleDecision{}
			}
			return oracleDecision{needsCollab: true}
		default:
			return oracleDecision{}
		}
	}

	switch f.Kind {
	case EventNewPR:
		if cfg.OnNewPR && matchesAuto {
			return oracleDecision{shouldReview: true, trigger: TriggerNewPR}
		}
		return evalMention()
	case EventNewPatch:
		if cfg.OnNewPatch && matchesAuto {
			return oracleDecision{shouldReview: true, trigger: TriggerNewPatch}
		}
		return oracleDecision{}
	case EventComment:
		if oracleHas(cfg.MentionDIDs, f.ActorDID) {
			return oracleDecision{}
		}
		return evalMention()
	default:
		return oracleDecision{}
	}
}

func TestPropMatcherEvaluateOracleAndSecurityInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cfg := genResolved(t)
		facts := genEventFacts(t)
		m := NewMatcher(cfg)

		got := m.Evaluate(facts)
		want := oracleEvaluate(cfg, facts)

		// 1. Differential oracle equivalence.
		if got.ShouldReview != want.shouldReview ||
			got.NeedsCollaborator != want.needsCollab ||
			got.Trigger != want.trigger {
			t.Fatalf("Evaluate mismatch:\n  got:  %+v\n  want: %+v\n  cfg:  %+v\n  facts:%+v", got, want, cfg, facts)
		}

		// 2. Structural invariants on Decision.
		if got.ShouldReview && got.NeedsCollaborator {
			t.Fatalf("Decision has both ShouldReview and NeedsCollaborator: %+v", got)
		}
		if got.ShouldReview && got.Trigger == TriggerNone {
			t.Fatalf("ShouldReview=true with TriggerNone: %+v", got)
		}
		if !got.ShouldReview && got.Trigger != TriggerNone {
			t.Fatalf("ShouldReview=false with non-empty Trigger %q: %+v", got.Trigger, got)
		}
		if got.Reason == "" {
			t.Fatalf("Decision has empty Reason: %+v", got)
		}

		// 3. IgnoreAuthorDIDs dominance.
		if facts.ActorDID != "" {
			if _, ignored := cfg.IgnoreAuthorDIDs[facts.ActorDID]; ignored {
				if got.ShouldReview || got.NeedsCollaborator {
					t.Fatalf("ignored actor %q was not skipped: %+v", facts.ActorDID, got)
				}
			}
		}

		// 4. Self-comment loop prevention.
		if facts.Kind == EventComment && facts.ActorDID != "" {
			if _, isBot := cfg.MentionDIDs[facts.ActorDID]; isBot {
				if got.ShouldReview || got.NeedsCollaborator {
					t.Fatalf("self-comment by bot %q was not skipped: %+v", facts.ActorDID, got)
				}
			}
		}

		// 5. Empty ActorDID never authorized for mention triggers under non-anyone policies,
		// even if OwnerDID is empty, ActorIsCollaborator is true, or "" was injected in AllowlistDIDs.
		if cfg.AllowedCallers != config.CallersAnyone {
			emptyActorFacts := facts
			emptyActorFacts.Kind = EventComment
			emptyActorFacts.ActorDID = ""
			emptyActorFacts.OwnerDID = ""
			emptyActorFacts.ActorIsCollaborator = true
			emptyActorFacts.CollaboratorKnown = false
			cfgWithEmptyAllow := cfg
			cfgWithEmptyAllow.AllowlistDIDs = make(map[string]struct{}, len(cfg.AllowlistDIDs)+1)
			for k := range cfg.AllowlistDIDs {
				cfgWithEmptyAllow.AllowlistDIDs[k] = struct{}{}
			}
			cfgWithEmptyAllow.AllowlistDIDs[""] = struct{}{}
			dEmpty := NewMatcher(cfgWithEmptyAllow).Evaluate(emptyActorFacts)
			if dEmpty.ShouldReview || dEmpty.NeedsCollaborator {
				t.Fatalf("empty ActorDID authorized under AllowedCallers=%q: %+v", cfg.AllowedCallers, dEmpty)
			}
		}

		// 6. 3-way CollaboratorKnown lazy lookup equivalence.
		fUnk := facts
		fUnk.CollaboratorKnown = false
		fUnk.ActorIsCollaborator = false
		fNotCollab := facts
		fNotCollab.CollaboratorKnown = true
		fNotCollab.ActorIsCollaborator = false
		fIsCollab := facts
		fIsCollab.CollaboratorKnown = true
		fIsCollab.ActorIsCollaborator = true

		dUnk := m.Evaluate(fUnk)
		dNotCollab := m.Evaluate(fNotCollab)
		dIsCollab := m.Evaluate(fIsCollab)

		if dNotCollab.NeedsCollaborator || dIsCollab.NeedsCollaborator {
			t.Fatalf("CollaboratorKnown=true still returned NeedsCollaborator=true: notCollab=%+v isCollab=%+v", dNotCollab, dIsCollab)
		}
		if !dUnk.NeedsCollaborator {
			if dUnk != dNotCollab || dUnk != dIsCollab {
				t.Fatalf("lazy lookup violated: NeedsCollaborator=false gave %+v, but notCollab=%+v isCollab=%+v", dUnk, dNotCollab, dIsCollab)
			}
		} else {
			if dUnk.ShouldReview {
				t.Fatalf("NeedsCollaborator=true must not set ShouldReview=true")
			}
			if !dIsCollab.ShouldReview || dIsCollab.Trigger != TriggerMention {
				t.Fatalf("NeedsCollaborator=true must approve when ActorIsCollaborator=true, got %+v", dIsCollab)
			}
			if dNotCollab.ShouldReview {
				t.Fatalf("NeedsCollaborator=true must reject when ActorIsCollaborator=false, got %+v", dNotCollab)
			}
		}

		// 7. RepoSlug case-insensitivity metamorphic invariant.
		if facts.RepoSlug != "" {
			upperFacts := facts
			upperFacts.RepoSlug = strings.ToUpper(facts.RepoSlug)
			lowerFacts := facts
			lowerFacts.RepoSlug = strings.ToLower(facts.RepoSlug)
			if m.Evaluate(upperFacts) != m.Evaluate(lowerFacts) {
				t.Fatalf("RepoSlug case changed decision: upper=%+v lower=%+v", m.Evaluate(upperFacts), m.Evaluate(lowerFacts))
			}
		}

		// 8. DID-only matching: substituting handles into DID fields never matches DID sets.
		handleFacts := facts
		handleFacts.RepoDID = "repo.tangled.org"
		handleFacts.OwnerDID = "alice.bsky.social"
		handleFacts.PRAuthorDID = "alice.bsky.social"
		handleFacts.ActorDID = "alice.bsky.social"
		handleFacts.ActorIsCollaborator = false
		handleFacts.CollaboratorKnown = true
		if ok, _ := m.MatchesAutoScope(handleFacts.RepoDID, handleFacts.OwnerDID, handleFacts.RepoSlug, handleFacts.PRAuthorDID); ok {
			t.Fatalf("MatchesAutoScope matched handle-only facts: %+v", handleFacts)
		}

		// 9. MentionHandles() returns strictly sorted handles.
		mh := m.MentionHandles()
		if !slices.IsSorted(mh) || len(mh) != len(cfg.MentionHandles) {
			t.Fatalf("MentionHandles() = %v, want sorted of len %d", mh, len(cfg.MentionHandles))
		}
	})
}

// --- Property tests for Resolve ---

type mockAccountResp struct {
	did    string
	handle string
	err    error
}

type mockRepoResp struct {
	meta RepoMetadata
	err  error
}

type fakeResolver struct {
	accounts     map[string]mockAccountResp
	repos        map[string]mockRepoResp
	accountCalls []string
	repoCalls    []string
}

func (f *fakeResolver) ResolveAccount(_ context.Context, handleOrDID string) (string, string, error) {
	f.accountCalls = append(f.accountCalls, handleOrDID)
	if resp, ok := f.accounts[handleOrDID]; ok {
		return resp.did, resp.handle, resp.err
	}
	return handleOrDID, "resolved.bsky.social", nil
}

func (f *fakeResolver) GetRepoByName(_ context.Context, ownerDID, slug string) (RepoMetadata, error) {
	key := ownerDID + "/" + slug
	f.repoCalls = append(f.repoCalls, key)
	if resp, ok := f.repos[key]; ok {
		return resp.meta, resp.err
	}
	return RepoMetadata{
		RepoDID:  "did:plc:resolvedrepoaaaaaaaaaaaa",
		OwnerDID: ownerDID,
		Slug:     slug,
	}, nil
}

func genValidDIDForScope(t *rapid.T, label string) string {
	return "did:plc:" + rapid.StringMatching(`[a-z2-7]{24}`).Draw(t, label)
}

func genHandleForScope(t *rapid.T, label string) string {
	h := rapid.StringMatching(`[a-z][a-z0-9]{1,7}\.[a-z]{2,5}`).Draw(t, label)
	if rapid.Bool().Draw(t, label+"_at") {
		return "@" + h
	}
	return h
}

func TestPropResolveDifferentialOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()

		genDIDListWithBlanks := func(label string) ([]string, map[string]struct{}) {
			n := rapid.IntRange(0, 3).Draw(t, label+"_n")
			raw := make([]string, 0, n+1)
			want := make(map[string]struct{}, n)
			for i := 0; i < n; i++ {
				did := genValidDIDForScope(t, fmt.Sprintf("%s_%d", label, i))
				want[did] = struct{}{}
				if rapid.Bool().Draw(t, fmt.Sprintf("%s_pad_%d", label, i)) {
					raw = append(raw, "  "+did+"  ")
				} else {
					raw = append(raw, did)
				}
			}
			if rapid.Bool().Draw(t, label+"_blank") {
				raw = append(raw, "   ")
			}
			return raw, want
		}

		owners, wantOwners := genDIDListWithBlanks("owners")
		authors, wantAuthors := genDIDListWithBlanks("authors")
		ignores, wantIgnores := genDIDListWithBlanks("ignores")
		allowlist, wantAllowlist := genDIDListWithBlanks("allowlist")
		accounts, wantMentionDIDs := genDIDListWithBlanks("accounts")

		mentionsEnabled := rapid.Bool().Draw(t, "mentions_enabled")
		accountMode := rapid.IntRange(0, 2).Draw(t, "account_mode") // 0=ok, 1=error, 2=mismatched DID

		resolver := &fakeResolver{
			accounts: make(map[string]mockAccountResp),
			repos:    make(map[string]mockRepoResp),
		}
		wantMentionHandles := make(map[string]struct{})
		expectAccountErr := false
		for did := range wantMentionDIDs {
			switch accountMode {
			case 0:
				h := rapid.StringMatching(`[A-Za-z][a-z0-9]{1,6}\.[a-z]{2,5}`).Draw(t, "acct_h_"+did[8:12])
				if rapid.Bool().Draw(t, "acct_at_"+did[8:12]) {
					h = "@" + h
				}
				resolver.accounts[did] = mockAccountResp{did: did, handle: h}
				if mentionsEnabled {
					wantMentionHandles[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "@"))] = struct{}{}
				}
			case 1:
				resolver.accounts[did] = mockAccountResp{err: errors.New("directory timeout")}
				if mentionsEnabled {
					expectAccountErr = true
				}
			case 2:
				resolver.accounts[did] = mockAccountResp{did: "did:plc:wrongdid0000000000000000", handle: "bot.bsky.social"}
				if mentionsEnabled {
					expectAccountErr = true
				}
			}
		}

		nRepos := rapid.IntRange(0, 4).Draw(t, "n_repos")
		var repos []string
		wantRepoDIDs := make(map[string]struct{})
		wantOwnerSlugs := make(map[string]struct{})
		wantResolvedCount := 0
		wantUnresolvedCount := 0
		wantRepoLookups := 0

		for i := 0; i < nRepos; i++ {
			if rapid.Bool().Draw(t, fmt.Sprintf("bare_repo_%d", i)) {
				did := genValidDIDForScope(t, fmt.Sprintf("repo_did_%d", i))
				repos = append(repos, did)
				wantRepoDIDs[did] = struct{}{}
			} else {
				owner := genValidDIDForScope(t, fmt.Sprintf("repo_owner_%d", i))
				slug := rapid.StringMatching(`[A-Za-z][a-zA-Z0-9_-]{1,8}`).Draw(t, fmt.Sprintf("repo_slug_%d", i))
				repos = append(repos, owner+"/"+slug)
				wantOwnerSlugs[owner+"/"+strings.ToLower(slug)] = struct{}{}
				wantRepoLookups++
				if rapid.Bool().Draw(t, fmt.Sprintf("repo_fail_%d", i)) {
					resolver.repos[owner+"/"+slug] = mockRepoResp{err: errors.New("repo not found")}
					wantUnresolvedCount++
				} else {
					resolvedDID := genValidDIDForScope(t, fmt.Sprintf("resolved_repo_%d", i))
					resolver.repos[owner+"/"+slug] = mockRepoResp{
						meta: RepoMetadata{RepoDID: resolvedDID, OwnerDID: owner, Slug: slug},
					}
					wantRepoDIDs[resolvedDID] = struct{}{}
					wantResolvedCount++
				}
			}
		}

		cfg := config.Config{
			Scope: config.ScopeConfig{
				Owners:        owners,
				Repos:         repos,
				Authors:       authors,
				IgnoreAuthors: ignores,
			},
			Triggers: config.TriggersConfig{
				OnNewPR:    rapid.Bool().Draw(t, "t_pr"),
				OnNewPatch: rapid.Bool().Draw(t, "t_patch"),
			},
			Mentions: config.MentionsConfig{
				Enabled:        mentionsEnabled,
				Accounts:       accounts,
				Scope:          config.MentionScopeConfigured,
				AllowedCallers: config.CallersCollaborators,
				Allowlist:      allowlist,
			},
		}

		res, err := Resolve(ctx, cfg, resolver)

		// Disabled mentions MUST NEVER call ResolveAccount.
		if !mentionsEnabled && len(resolver.accountCalls) != 0 {
			t.Fatalf("Resolve called ResolveAccount %d times when Mentions.Enabled=false", len(resolver.accountCalls))
		}
		if expectAccountErr {
			if err == nil {
				t.Fatalf("expected error from ResolveAccount failure/mismatch, got nil")
			}
			return
		}
		if err != nil {
			t.Fatalf("Resolve failed unexpectedly: %v", err)
		}

		if len(resolver.repoCalls) != wantRepoLookups {
			t.Fatalf("GetRepoByName calls = %d, want %d", len(resolver.repoCalls), wantRepoLookups)
		}
		if len(res.ResolvedRepos) != wantResolvedCount || len(res.UnresolvedRepos) != wantUnresolvedCount {
			t.Fatalf("repos resolved=%d/%d unresolved=%d/%d",
				len(res.ResolvedRepos), wantResolvedCount, len(res.UnresolvedRepos), wantUnresolvedCount)
		}
		for _, u := range res.UnresolvedRepos {
			if u.Raw == "" || u.Err == nil {
				t.Fatalf("invalid UnresolvedRepo entry: %+v", u)
			}
		}
		assertSetEqual(t, "OwnerDIDs", res.Scope.OwnerDIDs, wantOwners)
		assertSetEqual(t, "AuthorDIDs", res.Scope.AuthorDIDs, wantAuthors)
		assertSetEqual(t, "IgnoreAuthorDIDs", res.Scope.IgnoreAuthorDIDs, wantIgnores)
		assertSetEqual(t, "AllowlistDIDs", res.Scope.AllowlistDIDs, wantAllowlist)
		assertSetEqual(t, "MentionDIDs", res.Scope.MentionDIDs, wantMentionDIDs)
		assertSetEqual(t, "MentionHandles", res.Scope.MentionHandles, wantMentionHandles)
		assertSetEqual(t, "RepoDIDs", res.Scope.RepoDIDs, wantRepoDIDs)
		assertSetEqual(t, "RepoOwnerSlugs", res.Scope.RepoOwnerSlugs, wantOwnerSlugs)
	})
}

func assertSetEqual(t *rapid.T, name string, got, want map[string]struct{}) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s len mismatch: got %v, want %v", name, got, want)
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			t.Fatalf("%s missing key %q: got %v, want %v", name, k, got, want)
		}
	}
}

func TestPropResolveRejectsHandles(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		handle := genHandleForScope(t, "bad_handle")
		slug := rapid.StringMatching(`[a-z]{2,8}`).Draw(t, "slug")
		field := rapid.IntRange(0, 6).Draw(t, "field")

		cfg := config.Config{
			Mentions: config.MentionsConfig{Enabled: rapid.Bool().Draw(t, "enabled")},
		}
		switch field {
		case 0:
			cfg.Scope.Owners = []string{handle}
		case 1:
			cfg.Scope.Authors = []string{handle}
		case 2:
			cfg.Scope.IgnoreAuthors = []string{handle}
		case 3:
			cfg.Mentions.Accounts = []string{handle}
		case 4:
			cfg.Mentions.Allowlist = []string{handle}
		case 5:
			cfg.Scope.Repos = []string{handle}
		case 6:
			cfg.Scope.Repos = []string{handle + "/" + slug}
		}

		resolver := &fakeResolver{}
		if _, err := Resolve(context.Background(), cfg, resolver); err == nil {
			t.Fatalf("Resolve accepted handle %q in field %d", handle, field)
		}
		// Must fail before calling remote resolver!
		if len(resolver.accountCalls) != 0 || len(resolver.repoCalls) != 0 {
			t.Fatalf("Resolve made remote calls on invalid handle input: acct=%v repo=%v", resolver.accountCalls, resolver.repoCalls)
		}
	})
}

// --- Constructive + Adversarial oracle for ParseMentionCommand & ExtractMentions ---

func TestPropParseMentionCommandConstructiveAndAdversarial(t *testing.T) {
	cmdWords := map[string]MentionCommand{
		"review":      CommandReview,
		"rereview":    CommandReview,
		"full":        CommandReview,
		"walkthrough": CommandWalkthrough,
		"pause":       CommandPause,
		"resume":      CommandResume,
	}
	cmdKeys := []string{"review", "rereview", "full", "walkthrough", "pause", "resume"}

	rapid.Check(t, func(t *rapid.T) {
		botHandle := rapid.StringMatching(`[a-z][a-z0-9]{1,6}\.[a-z]{2,5}`).Draw(t, "bot_handle")
		otherHandle := "other." + botHandle

		botHandlesArg := []string{botHandle}
		if rapid.Bool().Draw(t, "bot_arg_decorated") {
			botHandlesArg = []string{"@" + strings.ToUpper(botHandle)}
		}

		// Build blank-line-separated blocks: decoys whose CommonMark structure
		// hides the directive, and top-level paragraphs that carry one.
		var blocks []string
		wantCmd := CommandNone
		afterList := false // an indented line after a list continues its last item

		nBlocks := rapid.IntRange(1, 6).Draw(t, "n_blocks")
		for i := 0; i < nBlocks; i++ {
			kind := rapid.IntRange(0, 9).Draw(t, fmt.Sprintf("blk_%d", i))
			word := rapid.SampledFrom(cmdKeys).Draw(t, fmt.Sprintf("word_%d", i))
			directive := "@" + botHandle + " " + word
			prevList := afterList
			afterList = false
			switch kind {
			case 0: // Fenced code block, top-level or nested in a list item or quote
				fence := strings.Repeat(rapid.SampledFrom([]string{"`", "~"}).Draw(t, fmt.Sprintf("fc_%d", i)), rapid.IntRange(3, 5).Draw(t, fmt.Sprintf("fl_%d", i)))
				block := rapid.SampledFrom([]string{
					fence + "markdown\n" + directive + "\n" + fence,
					"- " + fence + "\n  " + directive + "\n  " + fence,
					"1. " + fence + "\n   " + directive + "\n   " + fence,
					"> " + fence + "\n> " + directive + "\n> " + fence,
				}).Draw(t, fmt.Sprintf("fenced_%d", i))
				afterList = strings.HasPrefix(block, "-") || strings.HasPrefix(block, "1.")
				blocks = append(blocks, block)
			case 1: // Inline code span, possibly spanning lines
				ticks := strings.Repeat("`", rapid.IntRange(1, 3).Draw(t, fmt.Sprintf("it_%d", i)))
				blocks = append(blocks, rapid.SampledFrom([]string{
					ticks + directive + ticks,
					"text " + ticks + "\n" + directive + "\nend" + ticks + " text",
				}).Draw(t, fmt.Sprintf("span_%d", i)))
			case 2: // Indented code block, including space+tab reaching column 4
				indent := rapid.SampledFrom([]string{"    ", "     ", "\t", " \t", "   \t"}).Draw(t, fmt.Sprintf("ind_%d", i))
				blocks = append(blocks, indent+directive)
				afterList = prevList // an indented block after a list stays inside it
			case 3: // Block quote, including a lazy continuation line
				blocks = append(blocks, rapid.SampledFrom([]string{
					"> " + directive,
					"> quoted text\n" + directive,
					"> > nested\n" + directive,
				}).Draw(t, fmt.Sprintf("quote_%d", i)))
			case 4: // List item, including a continuation line
				afterList = true
				blocks = append(blocks, rapid.SampledFrom([]string{
					"- " + directive,
					"* item\n  " + directive,
					"1) item\n" + directive,
				}).Draw(t, fmt.Sprintf("list_%d", i)))
			case 5: // HTML block or heading
				blocks = append(blocks, rapid.SampledFrom([]string{
					"<!--\n" + directive + "\n-->",
					"<div>\n" + directive + "\n</div>",
					"# " + directive,
					directive + "\n---",
				}).Draw(t, fmt.Sprintf("other_%d", i)))
			case 6: // Non-standalone prose or wrong bot handle
				blocks = append(blocks, rapid.SampledFrom([]string{
					directive + " please",
					"please " + directive,
					"@" + otherHandle + " " + word,
					"@" + botHandle + " unknowncmd",
					"prose\n        " + directive,
				}).Draw(t, fmt.Sprintf("decoy_%d", i)))
			default: // Directive line in a top-level paragraph
				maxIndent := 3
				if prevList {
					maxIndent = 0
				}
				indent := strings.Repeat(" ", rapid.IntRange(0, maxIndent).Draw(t, fmt.Sprintf("ok_ind_%d", i)))
				h := botHandle
				if rapid.Bool().Draw(t, fmt.Sprintf("h_upper_%d", i)) {
					h = strings.ToUpper(h)
				}
				sep := rapid.SampledFrom([]string{" ", "  ", ": ", ", ", "\t"}).Draw(t, fmt.Sprintf("sep_%d", i))
				slash := rapid.SampledFrom([]string{"", "/"}).Draw(t, fmt.Sprintf("slash_%d", i))
				w := word
				if rapid.Bool().Draw(t, fmt.Sprintf("w_upper_%d", i)) {
					w = strings.ToUpper(w)
				}
				punct := rapid.SampledFrom([]string{"", ".", "!", "?", ":"}).Draw(t, fmt.Sprintf("punct_%d", i))
				cr := rapid.SampledFrom([]string{"", "\r"}).Draw(t, fmt.Sprintf("cr_%d", i))
				lead := rapid.SampledFrom([]string{"", "Some prose first.\n"}).Draw(t, fmt.Sprintf("lead_%d", i))
				blocks = append(blocks, lead+indent+"@"+h+sep+slash+w+punct+cr)
				if wantCmd == CommandNone {
					wantCmd = cmdWords[word]
				}
			}
		}

		text := strings.Join(blocks, "\n\n")
		got := ParseMentionCommand(text, botHandlesArg)
		if got != wantCmd {
			t.Fatalf("ParseMentionCommand = %q, want %q\nbot=%v\ntext:\n%s", got, wantCmd, botHandlesArg, text)
		}

		// Metamorphic case-insensitivity on botHandles.
		if gotLower := ParseMentionCommand(text, []string{strings.ToLower(botHandle)}); gotLower != got {
			t.Fatalf("bot handle case changed command: %q vs %q", gotLower, got)
		}
	})
}

func TestPropExtractMentionsAndTextHandles(t *testing.T) {
	if dids, handles := ExtractMentions(nil); dids != nil || handles != nil {
		t.Fatalf("ExtractMentions(nil) = (%v, %v), want (nil, nil)", dids, handles)
	}

	rapid.Check(t, func(t *rapid.T) {
		genPlainHandle := func(label string) string {
			a := rapid.StringMatching(`[a-z][a-z0-9]{1,5}`).Draw(t, label+"_a")
			b := rapid.StringMatching(`[a-z]{2,5}`).Draw(t, label+"_b")
			return a + "." + b
		}

		var wantDIDs []string
		wantDIDSeen := make(map[string]struct{})
		var wantHandles []string
		wantHandleSeen := make(map[string]struct{})

		addWantDID := func(d string) {
			if _, ok := wantDIDSeen[d]; !ok {
				wantDIDSeen[d] = struct{}{}
				wantDIDs = append(wantDIDs, d)
			}
		}
		addWantHandle := func(h string) {
			h = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "@"))
			if _, ok := wantHandleSeen[h]; !ok {
				wantHandleSeen[h] = struct{}{}
				wantHandles = append(wantHandles, h)
			}
		}

		// Structured facets.
		nFacets := rapid.IntRange(0, 3).Draw(t, "n_facets")
		var facets []*tangled.MarkupMarkdown_Mentions_Elem
		for i := 0; i < nFacets; i++ {
			switch rapid.IntRange(0, 2).Draw(t, fmt.Sprintf("facet_kind_%d", i)) {
			case 0: // nil or record mention (ignored)
				if rapid.Bool().Draw(t, fmt.Sprintf("nil_facet_%d", i)) {
					facets = append(facets, nil)
				} else {
					facets = append(facets, &tangled.MarkupMarkdown_Mentions_Elem{
						MarkupMarkdown_MentionRecord: &tangled.MarkupMarkdown_MentionRecord{Label: "42"},
					})
				}
			default:
				did := genValidDIDForScope(t, fmt.Sprintf("f_did_%d", i))
				h := genPlainHandle(fmt.Sprintf("f_h_%d", i))
				decorated := h
				if rapid.Bool().Draw(t, fmt.Sprintf("f_upper_%d", i)) {
					decorated = "@" + strings.ToUpper(h)
				}
				facets = append(facets, &tangled.MarkupMarkdown_Mentions_Elem{
					MarkupMarkdown_MentionUser: &tangled.MarkupMarkdown_MentionUser{
						Did:    did,
						Handle: decorated,
					},
				})
				addWantDID(did)
				addWantHandle(h)
			}
		}

		// Markdown prose with real mentions, code-hidden mentions, emails (ASCII + Unicode), and emoji boundaries.
		var textParts []string
		nParts := rapid.IntRange(1, 5).Draw(t, "n_parts")
		for i := 0; i < nParts; i++ {
			switch rapid.IntRange(0, 5).Draw(t, fmt.Sprintf("part_%d", i)) {
			case 0: // Plain mention with ASCII or Unicode non-identifier boundary (including 🐵 whose last UTF-8 byte is 0xB5!)
				h := genPlainHandle(fmt.Sprintf("p_h_%d", i))
				display := h
				if rapid.Bool().Draw(t, fmt.Sprintf("p_upper_%d", i)) {
					display = strings.ToUpper(h)
				}
				prefix := rapid.SampledFrom([]string{"", " ", "(", "[", "—", "🐵", "🚀", "《"}).Draw(t, fmt.Sprintf("pre_%d", i))
				suffix := rapid.SampledFrom([]string{"", ".", ",", ")", "!", " "}).Draw(t, fmt.Sprintf("suf_%d", i))
				textParts = append(textParts, prefix+"@"+display+suffix)
				addWantHandle(h)
			case 1: // Code block mention at any nesting (MUST be ignored)
				hidden := "@hidden" + genPlainHandle(fmt.Sprintf("fc_h_%d", i))
				textParts = append(textParts, rapid.SampledFrom([]string{
					"```\n" + hidden + "\n```",
					"- ```\n  " + hidden + "\n  ```",
					"> ~~~\n> " + hidden + "\n> ~~~",
					// The HTML comment ends any preceding list so the indent is code.
					"<!-- -->\n\n \t" + hidden,
				}).Draw(t, fmt.Sprintf("fc_kind_%d", i)))
			case 2: // Inline code span mention (MUST be ignored)
				hidden := "inline" + genPlainHandle(fmt.Sprintf("ic_h_%d", i))
				textParts = append(textParts, "`@"+hidden+"`")
			case 3: // ASCII email (MUST be ignored)
				domain := genPlainHandle(fmt.Sprintf("em_h_%d", i))
				textParts = append(textParts, "user@"+domain)
			case 4: // Unicode-letter email like café@domain (MUST be ignored)
				domain := genPlainHandle(fmt.Sprintf("uem_h_%d", i))
				textParts = append(textParts, "café@"+domain)
			case 5: // Non-plausible handle (no dot or consecutive dots — MUST be ignored)
				textParts = append(textParts, rapid.SampledFrom([]string{"@nodot", "@a..b", "@.", "@-"}).Draw(t, fmt.Sprintf("bad_%d", i)))
			}
		}

		md := &tangled.MarkupMarkdown{
			Text:     strings.Join(textParts, "\n\n"),
			Mentions: facets,
		}
		gotDIDs, gotHandles := ExtractMentions(md)

		if !slices.Equal(gotDIDs, wantDIDs) {
			t.Fatalf("ExtractMentions DIDs:\n got:  %v\n want: %v", gotDIDs, wantDIDs)
		}
		if !slices.Equal(gotHandles, wantHandles) {
			t.Fatalf("ExtractMentions handles:\n got:  %v\n want: %v\ntext:\n%s", gotHandles, wantHandles, md.Text)
		}
	})
}

func TestExtractTextHandlesUTF8BoundaryRegression(t *testing.T) {
	// Multi-byte UTF-8 letter before '@' (café@example.com) must not extract as a handle.
	if got := ExtractTextHandles("contact café@example.com for help"); len(got) != 0 {
		t.Fatalf("café@example.com extracted %v, want empty", got)
	}
	// Multi-byte UTF-8 emoji whose final byte is 0xB5 (same as 'µ') must still allow mention.
	if got := ExtractTextHandles("🐵@bot.bsky.social"); !slices.Equal(got, []string{"bot.bsky.social"}) {
		t.Fatalf("🐵@bot.bsky.social extracted %v, want [bot.bsky.social]", got)
	}
}
