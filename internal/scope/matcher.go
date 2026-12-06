package scope

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/markdown"
)

// EventKind identifies the Tangled record lifecycle event being evaluated.
type EventKind string

const (
	EventNewPR    EventKind = "new_pr"
	EventNewPatch EventKind = "new_patch"
	EventComment  EventKind = "comment"
)

// TriggerKind classifies why a review was scheduled.
type TriggerKind string

const (
	TriggerNone     TriggerKind = ""
	TriggerNewPR    TriggerKind = "new_pr"
	TriggerNewPatch TriggerKind = "new_patch"
	TriggerMention  TriggerKind = "mention"
)

// Resolved holds canonical DID/slug sets derived from user configuration.
type Resolved struct {
	OwnerDIDs        map[string]struct{}
	RepoDIDs         map[string]struct{}
	RepoOwnerSlugs   map[string]struct{} // "<ownerDID>/<lowercaseSlug>"
	AuthorDIDs       map[string]struct{}
	IgnoreAuthorDIDs map[string]struct{}

	OnNewPR    bool
	OnNewPatch bool

	MentionsEnabled bool
	MentionDIDs     map[string]struct{}
	MentionHandles  map[string]struct{} // lowercased handles without leading '@'
	MentionScope    string
	AllowedCallers  string
	AllowlistDIDs   map[string]struct{}
}

// EventFacts carries the resolved metadata for a single candidate Tangled event.
type EventFacts struct {
	Kind                EventKind
	RepoDID             string
	OwnerDID            string
	RepoSlug            string
	PRAuthorDID         string
	ActorDID            string
	ActorIsCollaborator bool
	CollaboratorKnown   bool
	MentionedDIDs       []string
	MentionedHandles    []string
}

// Decision is the deterministic output of evaluating an event against scope rules.
type Decision struct {
	ShouldReview      bool
	NeedsCollaborator bool
	Trigger           TriggerKind
	Reason            string
}

func skip(reason string) Decision {
	return Decision{ShouldReview: false, Trigger: TriggerNone, Reason: reason}
}

func review(trigger TriggerKind, reason string) Decision {
	return Decision{ShouldReview: true, Trigger: trigger, Reason: reason}
}

func needsCollaborator() Decision {
	return Decision{NeedsCollaborator: true, Reason: "collaborator membership check required"}
}

// Matcher evaluates Tangled PR and comment events against a Resolved scope policy.
type Matcher struct {
	cfg Resolved
}

// NewMatcher builds a Matcher from canonicalized scope sets.
func NewMatcher(cfg Resolved) *Matcher {
	return &Matcher{cfg: cfg}
}

// HasBotMention reports whether an event's text mentions any configured
// reviewer handle or DID, so callers can skip remote collaborator lookups.
func (m *Matcher) HasBotMention(mentionedDIDs, mentionedHandles []string) bool {
	if !m.cfg.MentionsEnabled {
		return false
	}
	for _, did := range mentionedDIDs {
		if contains(m.cfg.MentionDIDs, did) {
			return true
		}
	}
	for _, handle := range mentionedHandles {
		if contains(m.cfg.MentionHandles, normalizeHandle(handle)) {
			return true
		}
	}
	return false
}

// MatchesAutoScope reports whether a PR matches any configured auto-review scope:
// repo owner account, explicit repo, or PR author account (on any repo).
func (m *Matcher) MatchesAutoScope(repoDID, ownerDID, repoSlug, prAuthorDID string) (bool, string) {
	switch {
	case m.matchesExplicitRepo(repoDID, ownerDID, repoSlug):
		return true, "matched configured repo"
	case m.matchesOwner(ownerDID):
		return true, "matched configured owner account"
	case prAuthorDID != "" && contains(m.cfg.AuthorDIDs, prAuthorDID):
		return true, "matched configured PR author account"
	}
	return false, ""
}

// Evaluate decides whether an event should trigger an AI PR review.
// When facts.CollaboratorKnown is false and collaborator membership is required
// to decide a mention trigger, Evaluate returns NeedsCollaborator=true so the
// caller only runs remote collaborator lookups when strictly necessary.
func (m *Matcher) Evaluate(facts EventFacts) Decision {
	if facts.ActorDID != "" && contains(m.cfg.IgnoreAuthorDIDs, facts.ActorDID) {
		return skip("actor is ignored")
	}

	switch facts.Kind {
	case EventNewPR:
		if m.cfg.OnNewPR {
			if ok, reason := m.matchesAutoScope(facts); ok {
				return review(TriggerNewPR, reason)
			}
		}
		return m.evaluateMention(facts)

	case EventNewPatch:
		if !m.cfg.OnNewPatch {
			return skip("on_new_patch trigger disabled")
		}
		if ok, reason := m.matchesAutoScope(facts); ok {
			return review(TriggerNewPatch, reason)
		}
		return skip("patch outside configured scope")

	case EventComment:
		// Never let comments authored by the reviewer account itself trigger
		// another review turn (prevents self-reply loops).
		if facts.ActorDID != "" && contains(m.cfg.MentionDIDs, facts.ActorDID) {
			return skip("self-comment from reviewer account ignored")
		}
		return m.evaluateMention(facts)

	default:
		return skip("unsupported event kind")
	}
}

func (m *Matcher) matchesAutoScope(facts EventFacts) (bool, string) {
	return m.MatchesAutoScope(facts.RepoDID, facts.OwnerDID, facts.RepoSlug, facts.PRAuthorDID)
}

func (m *Matcher) evaluateMention(facts EventFacts) Decision {
	switch {
	case !m.cfg.MentionsEnabled:
		return skip("mentions disabled")
	case !m.HasBotMention(facts.MentionedDIDs, facts.MentionedHandles):
		return skip("no bot mention")
	case !m.matchesMentionScope(facts):
		return skip("mention outside configured mention scope")
	}
	allowed, needLookup := m.callerAllowed(facts)
	if needLookup {
		return needsCollaborator()
	}
	if !allowed {
		return skip("mention caller not allowed")
	}
	return review(TriggerMention, "matched @mention")
}

func (m *Matcher) matchesMentionScope(facts EventFacts) bool {
	switch m.cfg.MentionScope {
	case config.MentionScopeAny:
		return true
	case config.MentionScopeOwners:
		return m.matchesOwner(facts.OwnerDID)
	case config.MentionScopeRepos:
		return m.matchesExplicitRepo(facts.RepoDID, facts.OwnerDID, facts.RepoSlug)
	case config.MentionScopeConfigured, "":
		ok, _ := m.matchesAutoScope(facts)
		return ok
	default:
		return false
	}
}

func (m *Matcher) callerAllowed(facts EventFacts) (allowed, needsLookup bool) {
	switch m.cfg.AllowedCallers {
	case config.CallersAnyone:
		return true, false
	case config.CallersAllowlist:
		return facts.ActorDID != "" && contains(m.cfg.AllowlistDIDs, facts.ActorDID), false
	case config.CallersCollaborators, "":
		if facts.ActorDID == "" {
			return false, false
		}
		if facts.ActorDID == facts.OwnerDID {
			return true, false
		}
		if contains(m.cfg.AllowlistDIDs, facts.ActorDID) {
			return true, false
		}
		if facts.ActorIsCollaborator {
			return true, false
		}
		if facts.CollaboratorKnown {
			return false, false
		}
		return false, true
	default:
		return false, false
	}
}

func (m *Matcher) matchesOwner(ownerDID string) bool {
	return ownerDID != "" && contains(m.cfg.OwnerDIDs, ownerDID)
}

func (m *Matcher) matchesExplicitRepo(repoDID, ownerDID, repoSlug string) bool {
	if repoDID != "" && contains(m.cfg.RepoDIDs, repoDID) {
		return true
	}
	return ownerDID != "" && repoSlug != "" && contains(m.cfg.RepoOwnerSlugs, RepoKey(ownerDID, repoSlug))
}

func contains(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}

// RepoKey returns the normalized "<ownerDID>/<lowercaseSlug>" lookup key.
func RepoKey(ownerDID, slug string) string {
	return ownerDID + "/" + strings.ToLower(strings.TrimSpace(slug))
}

func normalizeHandle(handle string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(handle), "@"))
}

// orderedSet accumulates unique strings in first-seen order.
type orderedSet struct {
	seen  map[string]struct{}
	items []string
}

func (s *orderedSet) add(item string) {
	if s.seen == nil {
		s.seen = make(map[string]struct{})
	}
	if _, ok := s.seen[item]; ok {
		return
	}
	s.seen[item] = struct{}{}
	s.items = append(s.items, item)
}

// ExtractMentions collects mentioned user DIDs and handles from a Tangled
// markdown block. It reads both structured mentionUser facets and plain
// `@handle` tokens outside fenced and inline code blocks.
func ExtractMentions(md *tangled.MarkupMarkdown) (dids []string, handles []string) {
	if md == nil {
		return nil, nil
	}

	var didSet, handleSet orderedSet
	for _, item := range md.Mentions {
		if item == nil || item.MarkupMarkdown_MentionUser == nil {
			continue
		}
		user := item.MarkupMarkdown_MentionUser
		if user.Did != "" {
			didSet.add(user.Did)
		}
		if handle := normalizeHandle(user.Handle); handle != "" {
			handleSet.add(handle)
		}
	}
	for _, handle := range ExtractTextHandles(md.Text) {
		handleSet.add(handle)
	}
	return didSet.items, handleSet.items
}

// ExtractTextHandles finds `@handle` tokens in markdown text while skipping
// CommonMark fenced code blocks and multi-backtick/multiline inline code spans.
func ExtractTextHandles(text string) []string {
	var handles orderedSet
	prose := markdown.StripCode(text)
	for _, line := range strings.Split(prose, "\n") {
		scanLineHandles(line, &handles)
	}
	return handles.items
}

func scanLineHandles(line string, handles *orderedSet) {
	for i := 0; i < len(line); i++ {
		if line[i] != '@' {
			continue
		}
		// Require a non-identifier boundary before '@' so emails do not match.
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(line[:i])
			if isIdentifierBoundaryChar(prev) {
				continue
			}
		}
		start := i + 1
		end := start
		for end < len(line) && isHandleChar(line[end]) {
			end++
		}
		if candidate := strings.Trim(line[start:end], ".-"); isPlausibleHandle(candidate) {
			handles.add(strings.ToLower(candidate))
		}
		i = end - 1
	}
}

func isIdentifierBoundaryChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '-'
}

func isHandleChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '-'
}

// isPlausibleHandle requires at least two non-empty dot-separated labels.
func isPlausibleHandle(candidate string) bool {
	if len(candidate) < 3 || !strings.Contains(candidate, ".") {
		return false
	}
	for _, label := range strings.Split(candidate, ".") {
		if label == "" {
			return false
		}
	}
	return true
}
