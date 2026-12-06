package scope_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
	"pgregory.net/rapid"
)

var (
	actorPool  = []string{"", "did:plc:a1", "did:plc:a2", "did:plc:a3", "did:plc:bot", "did:plc:vip"}
	repoPool   = []string{"", "did:plc:r1", "did:plc:r2", "did:plc:r3"}
	slugPool   = []string{"", "thimble", "Thimble", "widget", "other"}
	handlePool = []string{"thimble.example.com", "THIMBLE.EXAMPLE.COM", "@thimble.example.com", "alice.example.com"}
)

func drawSubset(t *rapid.T, label string, universe []string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, item := range universe {
		if item == "" {
			continue
		}
		if rapid.Bool().Draw(t, label+"_"+item) {
			out[item] = struct{}{}
		}
	}
	return out
}

func drawResolved(t *rapid.T) scope.Resolved {
	ownerSlugs := make(map[string]struct{})
	for _, o := range actorPool {
		if o == "" {
			continue
		}
		for _, s := range []string{"thimble", "widget"} {
			if rapid.Bool().Draw(t, "os_"+o+"_"+s) {
				ownerSlugs[o+"/"+strings.ToLower(s)] = struct{}{}
			}
		}
	}
	mentionHandles := make(map[string]struct{})
	for _, h := range []string{"thimble.example.com", "alice.example.com"} {
		if rapid.Bool().Draw(t, "mh_"+h) {
			mentionHandles[h] = struct{}{}
		}
	}

	return scope.Resolved{
		OwnerDIDs:        drawSubset(t, "owners", actorPool),
		RepoDIDs:         drawSubset(t, "repos", repoPool),
		RepoOwnerSlugs:   ownerSlugs,
		AuthorDIDs:       drawSubset(t, "authors", actorPool),
		IgnoreAuthorDIDs: drawSubset(t, "ignore", actorPool),
		OnNewPR:          rapid.Bool().Draw(t, "onNewPR"),
		OnNewPatch:       rapid.Bool().Draw(t, "onNewPatch"),
		MentionsEnabled:  rapid.Bool().Draw(t, "mentionsEnabled"),
		MentionDIDs:      drawSubset(t, "mentionDIDs", actorPool),
		MentionHandles:   mentionHandles,
		MentionScope: rapid.SampledFrom([]string{
			config.MentionScopeConfigured,
			config.MentionScopeOwners,
			config.MentionScopeRepos,
			config.MentionScopeAny,
		}).Draw(t, "mentionScope"),
		AllowedCallers: rapid.SampledFrom([]string{
			config.CallersCollaborators,
			config.CallersAllowlist,
			config.CallersAnyone,
		}).Draw(t, "allowedCallers"),
		AllowlistDIDs: drawSubset(t, "allowlist", actorPool),
	}
}

func drawFacts(t *rapid.T) scope.EventFacts {
	return scope.EventFacts{
		Kind:                rapid.SampledFrom([]scope.EventKind{scope.EventNewPR, scope.EventNewPatch, scope.EventComment, scope.EventKind("unknown")}).Draw(t, "kind"),
		RepoDID:             rapid.SampledFrom(repoPool).Draw(t, "repoDID"),
		OwnerDID:            rapid.SampledFrom(actorPool).Draw(t, "ownerDID"),
		RepoSlug:            rapid.SampledFrom(slugPool).Draw(t, "repoSlug"),
		PRAuthorDID:         rapid.SampledFrom(actorPool).Draw(t, "prAuthor"),
		ActorDID:            rapid.SampledFrom(actorPool).Draw(t, "actor"),
		ActorIsCollaborator: rapid.Bool().Draw(t, "isCollab"),
		MentionedDIDs:       rapid.SliceOfN(rapid.SampledFrom(actorPool), 0, 3).Draw(t, "mentionedDIDs"),
		MentionedHandles:    rapid.SliceOfN(rapid.SampledFrom(handlePool), 0, 3).Draw(t, "mentionedHandles"),
	}
}

// referenceEvaluate is an independent specification of thimble's scope policy
// without calling any helper functions from package scope.
func referenceEvaluate(cfg scope.Resolved, f scope.EventFacts) (bool, scope.TriggerKind) {
	has := func(m map[string]struct{}, k string) bool {
		if k == "" {
			return false
		}
		_, ok := m[k]
		return ok
	}

	if has(cfg.IgnoreAuthorDIDs, f.ActorDID) {
		return false, scope.TriggerNone
	}

	normRepoKey := f.OwnerDID + "/" + strings.ToLower(strings.TrimSpace(f.RepoSlug))
	inOwner := has(cfg.OwnerDIDs, f.OwnerDID)
	inExplicitRepo := has(cfg.RepoDIDs, f.RepoDID) ||
		(f.OwnerDID != "" && strings.TrimSpace(f.RepoSlug) != "" && has(cfg.RepoOwnerSlugs, normRepoKey))
	inAutoScope := inExplicitRepo || inOwner || has(cfg.AuthorDIDs, f.PRAuthorDID)

	hasMention := false
	if cfg.MentionsEnabled {
		for _, d := range f.MentionedDIDs {
			if has(cfg.MentionDIDs, d) {
				hasMention = true
			}
		}
		for _, h := range f.MentionedHandles {
			norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "@"))
			if has(cfg.MentionHandles, norm) {
				hasMention = true
			}
		}
	}

	evalMention := func() (bool, scope.TriggerKind) {
		if !cfg.MentionsEnabled || !hasMention {
			return false, scope.TriggerNone
		}
		var scopeOK bool
		switch cfg.MentionScope {
		case config.MentionScopeAny:
			scopeOK = true
		case config.MentionScopeOwners:
			scopeOK = inOwner
		case config.MentionScopeRepos:
			scopeOK = inExplicitRepo
		case config.MentionScopeConfigured, "":
			scopeOK = inAutoScope
		}
		if !scopeOK {
			return false, scope.TriggerNone
		}
		var callerOK bool
		switch cfg.AllowedCallers {
		case config.CallersAnyone:
			callerOK = true
		case config.CallersAllowlist:
			callerOK = f.ActorDID != "" && has(cfg.AllowlistDIDs, f.ActorDID)
		case config.CallersCollaborators, "":
			callerOK = f.ActorDID != "" && (f.ActorDID == f.OwnerDID || f.ActorIsCollaborator || has(cfg.AllowlistDIDs, f.ActorDID))
		}
		if !callerOK {
			return false, scope.TriggerNone
		}
		return true, scope.TriggerMention
	}

	switch f.Kind {
	case scope.EventNewPR:
		if cfg.OnNewPR && inAutoScope {
			return true, scope.TriggerNewPR
		}
		return evalMention()
	case scope.EventNewPatch:
		if cfg.OnNewPatch && inAutoScope {
			return true, scope.TriggerNewPatch
		}
		return false, scope.TriggerNone
	case scope.EventComment:
		if has(cfg.MentionDIDs, f.ActorDID) {
			return false, scope.TriggerNone
		}
		return evalMention()
	default:
		return false, scope.TriggerNone
	}
}

func TestMatcherMatchesReferenceOracleAndSecurityInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cfg := drawResolved(t)
		facts := drawFacts(t)

		m := scope.NewMatcher(cfg)
		got := m.Evaluate(facts)
		wantReview, wantTrigger := referenceEvaluate(cfg, facts)

		if got.ShouldReview != wantReview || got.Trigger != wantTrigger {
			t.Fatalf("Evaluate mismatch: got (%v, %q, %q), want (%v, %q)",
				got.ShouldReview, got.Trigger, got.Reason, wantReview, wantTrigger)
		}

		// Security invariants asserted independently of the oracle.
		if _, ignored := cfg.IgnoreAuthorDIDs[facts.ActorDID]; ignored && facts.ActorDID != "" && got.ShouldReview {
			t.Fatalf("ignored actor %q triggered review: %+v", facts.ActorDID, got)
		}
		if facts.Kind == scope.EventComment {
			if _, self := cfg.MentionDIDs[facts.ActorDID]; self && facts.ActorDID != "" && got.ShouldReview {
				t.Fatalf("self-comment by bot %q triggered review loop", facts.ActorDID)
			}
		}
		if got.Trigger == scope.TriggerMention && !cfg.MentionsEnabled {
			t.Fatal("TriggerMention returned when MentionsEnabled=false")
		}
		if got.Trigger == scope.TriggerMention && cfg.AllowedCallers == config.CallersAllowlist {
			if _, ok := cfg.AllowlistDIDs[facts.ActorDID]; !ok {
				t.Fatalf("non-allowlisted actor %q triggered mention under CallersAllowlist", facts.ActorDID)
			}
		}
		if got.ShouldReview && got.Trigger == scope.TriggerNone {
			t.Fatal("ShouldReview=true must have a non-empty Trigger")
		}
		if !got.ShouldReview && got.Trigger != scope.TriggerNone {
			t.Fatalf("ShouldReview=false had non-empty Trigger %q", got.Trigger)
		}
		if got.NeedsCollaborator {
			if got.ShouldReview {
				t.Fatal("NeedsCollaborator=true must have ShouldReview=false")
			}
			yes := facts
			yes.CollaboratorKnown = true
			yes.ActorIsCollaborator = true
			yesDec := m.Evaluate(yes)
			if !yesDec.ShouldReview || yesDec.Trigger != scope.TriggerMention || yesDec.NeedsCollaborator {
				t.Fatalf("re-evaluating NeedsCollaborator with true yielded %+v", yesDec)
			}
			no := facts
			no.CollaboratorKnown = true
			no.ActorIsCollaborator = false
			noDec := m.Evaluate(no)
			if noDec.ShouldReview || noDec.NeedsCollaborator {
				t.Fatalf("re-evaluating NeedsCollaborator with false yielded %+v", noDec)
			}
		}
	})
}

func TestExtractMentionsExactModelAndNoiseResistance(t *testing.T) {
	handleGen := rapid.StringMatching(`[a-z][a-z0-9]{1,8}\.[a-z]{2,4}`)
	rapid.Check(t, func(t *rapid.T) {
		structured := rapid.SliceOfN(handleGen, 0, 3).Draw(t, "structured")
		plain := rapid.SliceOfN(handleGen, 0, 3).Draw(t, "plain")
		distractor := rapid.SliceOfN(handleGen, 0, 2).Draw(t, "distractors")

		wantDIDs := make(map[string]struct{})
		wantHandles := make(map[string]struct{})

		var elems []*tangled.MarkupMarkdown_Mentions_Elem
		for _, h := range structured {
			d := "did:plc:" + h
			wantDIDs[d] = struct{}{}
			wantHandles[h] = struct{}{}
			elems = append(elems, &tangled.MarkupMarkdown_Mentions_Elem{
				MarkupMarkdown_MentionUser: &tangled.MarkupMarkdown_MentionUser{
					Handle: strings.ToUpper(h),
					Did:    d,
				},
			})
		}

		var parts []string
		for _, h := range plain {
			wantHandles[h] = struct{}{}
			// Emit duplicates in mixed case with trailing punctuation.
			parts = append(parts, "ping @"+strings.ToUpper(h)+", again (@"+h+".)")
		}
		for _, h := range distractor {
			// Emails, inline code, and fenced code blocks must NOT trigger mentions.
			parts = append(parts, "mail user@"+h+" and `@"+h+"`\n```\n@"+h+"\n```")
		}

		dids, handles := scope.ExtractMentions(&tangled.MarkupMarkdown{
			Text:     strings.Join(parts, "\n"),
			Mentions: elems,
		})

		gotDIDs := slices.Clone(dids)
		gotHandles := slices.Clone(handles)
		slices.Sort(gotDIDs)
		slices.Sort(gotHandles)

		var expDIDs, expHandles []string
		for d := range wantDIDs {
			expDIDs = append(expDIDs, d)
		}
		for h := range wantHandles {
			expHandles = append(expHandles, h)
		}
		slices.Sort(expDIDs)
		slices.Sort(expHandles)

		if !slices.Equal(gotDIDs, expDIDs) {
			t.Fatalf("DIDs = %v, want %v", gotDIDs, expDIDs)
		}
		if !slices.Equal(gotHandles, expHandles) {
			t.Fatalf("handles = %v, want %v (text=%q)", gotHandles, expHandles, strings.Join(parts, "\n"))
		}
	})
}
