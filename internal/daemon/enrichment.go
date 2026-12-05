package daemon

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/prompt"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

const (
	maxLinkedIssues       = 5
	maxCandidateIssueRefs = 15
	maxFailingWorkflows   = 3
	maxWorkflowLogTailLen = 4 * 1024
	enrichmentTimeout     = 8 * time.Second
)

// IssueRef identifies a candidate Tangled issue or pull request reference
// extracted from PR text.
type IssueRef struct {
	Repo string // "owner/slug"
	Rkey string
}

var (
	// Matches candidate shorthand `#3lf4abc234567` (13-char TID) or `#123` (numeric).
	// Put TID first because Go's regexp uses leftmost-first alternation and TIDs start with 2/3.
	shorthandIssueRe = regexp.MustCompile(`#([23][2-7a-z]{12}|[0-9]{1,10})`)
	// Validates a complete ticket rkey (either 13-char ATProto TID or 1-10 digit numeric ID).
	validTicketRkeyRe = regexp.MustCompile(`^([23][2-7a-z]{12}|[0-9]{1,10})$`)
	// Matches explicit Tangled issue/PR URLs: https://<host>/<owner>/<slug>/(issues|pulls)/<rkey>
	tangledTicketURLRe = regexp.MustCompile(`https?://([A-Za-z0-9.-]+(?::[0-9]+)?)/([A-Za-z0-9._:-]+/[A-Za-z0-9._-]+)/(?:issues|pulls)/([A-Za-z0-9._-]+)`)
	// Matches any HTTP(S) URL so URL fragments like https://example.org/#123 are
	// excluded before scanning shorthand `#123` references.
	anyURLRe = regexp.MustCompile(`https?://[^\s<>)\]]+`)
	// Matches Markdown link destinations `](...)` so destinations are not scanned
	// as shorthand issue references while keeping link display text intact.
	mdLinkDestRe = regexp.MustCompile(`\]\([^)\n]*\)`)
)

// ExtractIssueRefs parses deduplicated issue/PR references from Markdown text
// while skipping fenced code blocks and inline code spans.
func ExtractIssueRefs(text, defaultRepo, gitHost, selfRkey string) []IssueRef {
	return extractIssueCandidates(text, defaultRepo, gitHost, selfRkey, maxLinkedIssues)
}

func extractIssueCandidates(text, defaultRepo, gitHost, selfRkey string, limit int) []IssueRef {
	cleaned := stripMarkdownCode(text)
	wantHost := hostFromURL(gitHost)

	type refKey struct {
		repo string
		rkey string
	}
	seen := make(map[refKey]struct{})
	var refs []IssueRef
	add := func(repo, rkey string) {
		repo = strings.TrimSpace(repo)
		rkey = strings.TrimRight(strings.TrimSpace(rkey), ".,;:!?)>]*_~\"'")
		if repo == "" || !validTicketRkeyRe.MatchString(rkey) {
			return
		}
		if strings.EqualFold(repo, strings.TrimSpace(defaultRepo)) && rkey == strings.TrimSpace(selfRkey) {
			return
		}
		key := refKey{repo: strings.ToLower(repo), rkey: rkey}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		refs = append(refs, IssueRef{Repo: repo, Rkey: rkey})
	}

	for _, match := range tangledTicketURLRe.FindAllStringSubmatch(cleaned, -1) {
		if len(match) != 4 {
			continue
		}
		if wantHost != "" && !strings.EqualFold(match[1], wantHost) {
			continue
		}
		add(match[2], match[3])
	}

	if strings.Contains(defaultRepo, "/") {
		// Strip Markdown link destinations and bare URLs before scanning
		// shorthand `#123` refs so URL fragments like https://example.org/#123
		// are never misread as local repository tickets.
		prose := mdLinkDestRe.ReplaceAllString(cleaned, "] ")
		prose = anyURLRe.ReplaceAllString(prose, " ")
		for _, loc := range shorthandIssueRe.FindAllStringSubmatchIndex(prose, -1) {
			if len(loc) != 4 {
				continue
			}
			if loc[0] > 0 && !isIssuePrefixDelim(prose[loc[0]-1]) {
				continue
			}
			if loc[1] < len(prose) && !isIssueSuffixDelim(prose[loc[1]]) {
				continue
			}
			add(defaultRepo, prose[loc[2]:loc[3]])
		}
	}

	if limit > 0 && len(refs) > limit {
		refs = refs[:limit]
	}
	return refs
}

func isIssuePrefixDelim(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' ||
		ch == '(' || ch == '[' || ch == '{' || ch == ':' || ch == ',' ||
		ch == '*' || ch == '_' || ch == '~' || ch == '"' || ch == '\''
}

func isIssueSuffixDelim(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' ||
		ch == ')' || ch == ']' || ch == '}' || ch == ',' || ch == '.' ||
		ch == ';' || ch == ':' || ch == '!' || ch == '?' ||
		ch == '*' || ch == '_' || ch == '~' || ch == '"' || ch == '\''
}

// collectLinkedIssues resolves referenced issues/PRs on Tangled and builds
// verified canonical Tangled web URLs (using /issues/<rkey> for issues and
// /pulls/<rkey> when the referenced ticket is a pull request).
func (d *Daemon) collectLinkedIssues(ctx context.Context, title, body, repoTarget, selfTicketURI, selfRkey string) []prompt.LinkedIssueContext {
	refs := extractIssueCandidates(title+"\n"+body, repoTarget, d.cfg.Tangled.GitHost, selfRkey, maxCandidateIssueRefs)
	if len(refs) == 0 {
		return nil
	}

	gitHost := strings.TrimRight(strings.TrimSpace(d.cfg.Tangled.GitHost), "/")
	lookupCtx, cancel := context.WithTimeout(ctx, enrichmentTimeout)
	defer cancel()

	seenURI := make(map[string]struct{})
	if self := strings.TrimSpace(selfTicketURI); self != "" {
		seenURI[self] = struct{}{}
	}

	var out []prompt.LinkedIssueContext
	for _, ref := range refs {
		detail, err := d.tangled.ViewIssue(lookupCtx, ref.Repo, ref.Rkey)
		if err != nil || detail == nil {
			continue
		}
		if uri := strings.TrimSpace(detail.URI); uri != "" {
			if _, dup := seenURI[uri]; dup {
				continue
			}
			seenURI[uri] = struct{}{}
		}
		rkey := strings.TrimSpace(detail.Rkey)
		if rkey == "" {
			rkey = ref.Rkey
		}
		ticketKind := "issues"
		if strings.TrimSpace(detail.TargetBranch) != "" {
			ticketKind = "pulls"
		}
		webURL := ""
		if gitHost != "" && strings.Contains(ref.Repo, "/") {
			webURL = fmt.Sprintf("%s/%s/%s/%s", gitHost, ref.Repo, ticketKind, url.PathEscape(rkey))
		}
		out = append(out, prompt.LinkedIssueContext{
			Repo:  ref.Repo,
			Rkey:  rkey,
			URL:   webURL,
			Title: strings.TrimSpace(detail.Title),
			State: strings.TrimSpace(detail.State),
			Body:  strings.TrimSpace(detail.Body),
		})
		if len(out) >= maxLinkedIssues {
			break
		}
	}
	return out
}

type commitPipelineLister interface {
	ListPipelinesForCommit(ctx context.Context, repoRef, commit string) (*tangledclient.PipelineListView, error)
}

// collectFailingCI inspects Spindle CI pipelines for headOID and returns any
// failed workflows with verified `/pipelines/<id>/workflow/<id>` URLs and
// rolling-tail log excerpts.
func (d *Daemon) collectFailingCI(ctx context.Context, repoTarget, headOID, sourceBranch, targetBranch string) []prompt.FailingWorkflowContext {
	headOID = strings.TrimSpace(headOID)
	if headOID == "" || strings.TrimSpace(repoTarget) == "" {
		return nil
	}

	ciCtx, cancel := context.WithTimeout(ctx, enrichmentTimeout)
	defer cancel()

	var (
		list *tangledclient.PipelineListView
		err  error
	)
	if cq, ok := d.tangled.(commitPipelineLister); ok {
		list, err = cq.ListPipelinesForCommit(ciCtx, repoTarget, headOID)
	} else {
		list, err = d.tangled.ListPipelines(ciCtx, repoTarget)
	}
	if err != nil || list == nil || len(list.Pipelines) == 0 {
		return nil
	}

	matched := selectMatchingPipeline(list.Pipelines, headOID, sourceBranch, targetBranch)
	if matched == nil {
		return nil
	}

	gitHost := strings.TrimRight(strings.TrimSpace(d.cfg.Tangled.GitHost), "/")
	var failing []prompt.FailingWorkflowContext
	for _, wf := range matched.Workflows {
		if !isFailedWorkflowStatus(wf.Status) {
			continue
		}
		wfName := strings.TrimSpace(wf.Name)
		wfID := strings.TrimSpace(wf.ID)
		if wfID == "" {
			wfID = wfName
		}
		if wfName == "" {
			wfName = wfID
		}
		webURL := ""
		if gitHost != "" && strings.Contains(repoTarget, "/") && matched.ID != "" && wfID != "" {
			webURL = fmt.Sprintf("%s/%s/pipelines/%s/workflow/%s",
				gitHost,
				repoTarget,
				url.PathEscape(matched.ID),
				url.PathEscape(wfID),
			)
		}

		logTail := ""
		if wfID != "" {
			logs, lerr := d.tangled.CollectPipelineLogs(ciCtx, repoTarget, matched.ID, spindle.LogCollectionOptions{
				Workflows:     []string{wfID},
				MaxEvents:     300,
				MaxBytes:      16 * 1024,
				Tail:          true,
				MaxReadEvents: 5000,
				MaxReadBytes:  2 << 20,
				Timeout:       5 * time.Second,
			})
			if lerr == nil && logs != nil {
				logTail = formatLogTail(logs, maxWorkflowLogTailLen)
			}
		}

		failing = append(failing, prompt.FailingWorkflowContext{
			PipelineID:   matched.ID,
			WorkflowName: wfName,
			Status:       strings.TrimSpace(wf.Status),
			Error:        strings.TrimSpace(wf.Error),
			URL:          webURL,
			LogTail:      logTail,
		})
		if len(failing) >= maxFailingWorkflows {
			break
		}
	}
	return failing
}

// selectMatchingPipeline picks the most relevant pipeline for headOID, preferring
// PR-triggered runs (and branch matches when present) over push runs and newer
// pipelines over older ones.
func selectMatchingPipeline(pipelines []spindle.Pipeline, headOID, sourceBranch, targetBranch string) *spindle.Pipeline {
	var (
		best      *spindle.Pipeline
		bestScore = -1
		bestTime  time.Time
		bestHasTS bool
	)
	for i := range pipelines {
		p := &pipelines[i]
		if !commitsMatch(p.Commit, headOID) {
			continue
		}
		score := pipelineTriggerScore(p.Trigger, sourceBranch, targetBranch)
		ts, hasTS := parsePipelineTime(p.CreatedAt)

		better := false
		switch {
		case best == nil:
			better = true
		case score != bestScore:
			better = score > bestScore
		case hasTS && bestHasTS:
			better = ts.After(bestTime)
		case hasTS && !bestHasTS:
			better = true
		}
		if better {
			best = p
			bestScore = score
			bestTime = ts
			bestHasTS = hasTS
		}
	}
	return best
}

func pipelineTriggerScore(trigger map[string]any, sourceBranch, targetBranch string) int {
	if len(trigger) == 0 {
		return 1
	}
	kind := strings.ToLower(strings.TrimSpace(fmt.Sprint(trigger["kind"])))
	if kind == "<nil>" {
		kind = ""
	}
	if _, hasPR := trigger["pullRequest"]; hasPR {
		kind = "pull_request"
	} else if _, hasPR := trigger["pull_request"]; hasPR {
		kind = "pull_request"
	} else if _, hasPR := trigger["pr"]; hasPR {
		kind = "pull_request"
	}

	score := 1
	switch {
	case strings.Contains(kind, "pull") || kind == "pr":
		score = 3
	case kind == "push":
		score = 0
	}

	if score >= 3 && (sourceBranch != "" || targetBranch != "") {
		flat := strings.ToLower(fmt.Sprint(trigger))
		if sourceBranch != "" && strings.Contains(flat, strings.ToLower(sourceBranch)) {
			score++
		}
		if targetBranch != "" && strings.Contains(flat, strings.ToLower(targetBranch)) {
			score++
		}
	}
	return score
}

func parsePipelineTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, true
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts, true
	}
	return time.Time{}, false
}

func isFailedWorkflowStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "error", "timed_out", "timeout":
		return true
	default:
		return false
	}
}

func commitsMatch(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if len(a) >= 7 && len(b) >= 7 {
		return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
	}
	return false
}

func formatLogTail(res *spindle.LogCollectionResult, maxBytes int) string {
	if res == nil || len(res.Events) == 0 {
		return ""
	}
	var lines []string
	for _, ev := range res.Events {
		switch {
		case ev.Data != nil && strings.TrimSpace(ev.Data.Content) != "":
			lines = append(lines, ev.Data.Content)
		case ev.Control != nil && (strings.TrimSpace(ev.Control.Outcome) != "" || strings.TrimSpace(ev.Control.Content) != ""):
			msg := strings.TrimSpace(ev.Control.Content)
			if ev.Control.Outcome != "" {
				msg = fmt.Sprintf("[step %d %s] %s", ev.Control.Step, ev.Control.Outcome, msg)
			}
			if strings.TrimSpace(msg) != "" {
				lines = append(lines, strings.TrimSpace(msg))
			}
		}
	}
	joined := strings.Join(lines, "\n")
	if joined == "" {
		return ""
	}

	slicedTail := false
	if maxBytes > 0 && len(joined) > maxBytes {
		start := len(joined) - maxBytes
		// Advance to the next newline boundary when present so we don't start
		// mid-line; otherwise advance to a valid UTF-8 rune boundary.
		if nl := strings.IndexByte(joined[start:], '\n'); nl >= 0 && start+nl+1 < len(joined) {
			start += nl + 1
		} else {
			for start < len(joined) && !utf8.RuneStart(joined[start]) {
				start++
			}
		}
		joined = joined[start:]
		slicedTail = true
	}

	stop := strings.TrimSpace(res.StopReason)
	switch {
	case stop != "" && stop != "eof":
		return fmt.Sprintf("... (partial log; stream stopped: %s)\n%s", stop, joined)
	case res.Truncated || slicedTail:
		return "... (showing tail)\n" + joined
	default:
		return joined
	}
}

func hostFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Host)
}

// stripMarkdownCode removes fenced code blocks and inline backtick spans so
// code snippets like `#123` are not parsed as issue references.
func stripMarkdownCode(text string) string {
	var (
		out         strings.Builder
		inFence     bool
		fenceMarker byte
		fenceLen    int
	)
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if marker, n := markdownFenceStart(trimmed); n >= 3 {
				inFence = true
				fenceMarker = marker
				fenceLen = n
				continue
			}
		} else {
			if isMarkdownFenceEnd(trimmed, fenceMarker, fenceLen) {
				inFence = false
				fenceMarker = 0
				fenceLen = 0
			}
			continue
		}

		// Strip inline `code` spans on this line.
		inCode := false
		for i := 0; i < len(line); i++ {
			if line[i] == '`' {
				inCode = !inCode
				out.WriteByte(' ')
				continue
			}
			if !inCode {
				out.WriteByte(line[i])
			}
		}
		out.WriteByte('\n')
	}
	return out.String()
}

func markdownFenceStart(trimmed string) (byte, int) {
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0
	}
	return ch, n
}

func isMarkdownFenceEnd(trimmed string, marker byte, minLen int) bool {
	if len(trimmed) < minLen || trimmed[0] != marker {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == marker {
		n++
	}
	return n >= minLen && strings.TrimSpace(trimmed[n:]) == ""
}
