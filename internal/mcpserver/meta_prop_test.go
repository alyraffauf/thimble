package mcpserver_test

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/mcpserver"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"pgregory.net/rapid"
)

func TestAllowsTargetMatchesReferenceSecurityModel(t *testing.T) {
	repoUniverse := []string{"", "alice.example.com/widget", "ALICE.EXAMPLE.COM/WIDGET", "  alice.example.com/widget ", "did:plc:repo1", "did:plc:repo2", "bob/other"}
	rkeyUniverse := []string{"", "42", " 42 ", "99", "3lf4abcd12345"}

	rapid.Check(t, func(t *rapid.T) {
		allowedRepoDID := rapid.SampledFrom([]string{"", "did:plc:repo1", " did:plc:repo2 "}).Draw(t, "allowedRepoDID")
		allowedRepos := rapid.SliceOfN(rapid.SampledFrom(repoUniverse), 0, 4).Draw(t, "allowedRepos")
		allowedRkey := rapid.SampledFrom(rkeyUniverse).Draw(t, "allowedRkey")
		repo := rapid.SampledFrom(repoUniverse).Draw(t, "repo")
		rkey := rapid.SampledFrom(rkeyUniverse).Draw(t, "rkey")

		sc := mcpserver.SessionContext{
			AllowedRepoDID: allowedRepoDID,
			AllowedRepos:   allowedRepos,
			AllowedRkey:    allowedRkey,
		}
		err := sc.AllowsTarget(repo, rkey)

		// Independent reference check.
		normRepo := strings.TrimSpace(repo)
		normDID := strings.TrimSpace(allowedRepoDID)
		repoOK := len(allowedRepos) == 0 && normDID == ""
		if !repoOK {
			if normDID != "" && strings.EqualFold(normRepo, normDID) {
				repoOK = true
			}
			for _, a := range allowedRepos {
				if strings.EqualFold(normRepo, strings.TrimSpace(a)) {
					repoOK = true
					break
				}
			}
		}
		rkeyOK := strings.TrimSpace(allowedRkey) == "" || strings.TrimSpace(rkey) == strings.TrimSpace(allowedRkey)
		wantOK := repoOK && rkeyOK

		if (err == nil) != wantOK {
			t.Fatalf("AllowsTarget(%q, %q) with allowed=(%q, %v, %q): err=%v, wantOK=%v",
				repo, rkey, allowedRepoDID, allowedRepos, allowedRkey, err, wantOK)
		}
	})
}

type metaStateMachine struct {
	metaPath     string
	receiptsPath string
	hasMeta      bool
	metaModel    mcpserver.SessionContext
	receipts     []mcpserver.CommentReceipt
}

func (m *metaStateMachine) WriteMeta(t *rapid.T) {
	sc := mcpserver.SessionContext{
		Meta: reviewformat.Meta{
			Trigger:      rapid.SampledFrom([]scope.TriggerKind{scope.TriggerNewPR, scope.TriggerNewPatch, scope.TriggerMention}).Draw(t, "trigger"),
			ModelID:      rapid.StringN(0, 24, -1).Draw(t, "modelID"),
			ThoughtLevel: rapid.SampledFrom([]string{"", "low", "high"}).Draw(t, "effort"),
			AgentName:    rapid.StringN(0, 16, -1).Draw(t, "agent"),
			HeadOID:      rapid.StringMatching(`[0-9a-f]{0,40}`).Draw(t, "head"),
		},
		AllowedRepoDID: rapid.SampledFrom([]string{"", "did:plc:r1"}).Draw(t, "repoDID"),
		AllowedRepos:   rapid.SliceOfN(rapid.SampledFrom([]string{"alice/repo", "did:plc:r1"}), 0, 2).Draw(t, "repos"),
		AllowedRkey:    rapid.SampledFrom([]string{"", "42", "99"}).Draw(t, "rkey"),
		PatchURI:       rapid.SampledFrom([]string{"", "at://did:plc:r1/org.tangled.review.patch/p1"}).Draw(t, "patchURI"),
		PatchCID:       rapid.SampledFrom([]string{"", "bafypatch1"}).Draw(t, "patchCID"),
	}
	if len(sc.AllowedRepos) == 0 {
		sc.AllowedRepos = nil
	}
	if err := mcpserver.WriteSessionContext(m.metaPath, sc); err != nil {
		t.Fatalf("WriteSessionContext: %v", err)
	}
	m.hasMeta = true
	m.metaModel = sc
}

func (m *metaStateMachine) AppendReceipt(t *rapid.T) {
	r := mcpserver.CommentReceipt{
		URI:       "at://did:plc:r1/org.tangled.feed.comment/" + rapid.StringMatching(`[a-z0-9]{4,8}`).Draw(t, "rkey"),
		CID:       "bafy" + rapid.StringMatching(`[a-z0-9]{8}`).Draw(t, "cid"),
		Repo:      rapid.SampledFrom([]string{"alice/repo", "did:plc:r1"}).Draw(t, "repo"),
		Rkey:      rapid.SampledFrom([]string{"42", "99"}).Draw(t, "prRkey"),
		ModelID:   rapid.StringN(0, 20, -1).Draw(t, "modelID"),
		AgentName: rapid.StringN(0, 16, -1).Draw(t, "agent"),
	}
	if err := mcpserver.AppendReceipt(m.receiptsPath, r); err != nil {
		t.Fatalf("AppendReceipt: %v", err)
	}
	m.receipts = append(m.receipts, r)
}

func (m *metaStateMachine) Check(t *rapid.T) {
	gotMeta, err := mcpserver.ReadSessionContext(m.metaPath)
	if !m.hasMeta {
		if err == nil {
			t.Fatalf("ReadSessionContext(%q) succeeded before first write; expected fail-closed error", m.metaPath)
		}
	} else {
		if err != nil {
			t.Fatalf("ReadSessionContext: %v", err)
		}
		if !reflect.DeepEqual(gotMeta, m.metaModel) {
			t.Fatalf("SessionContext mismatch:\n got: %+v\nwant: %+v", gotMeta, m.metaModel)
		}
	}

	gotReceipts, err := mcpserver.ReadReceipts(m.receiptsPath)
	if err != nil {
		t.Fatalf("ReadReceipts: %v", err)
	}
	if len(gotReceipts) != len(m.receipts) {
		t.Fatalf("receipts len=%d, want %d", len(gotReceipts), len(m.receipts))
	}
	if len(gotReceipts) > 0 && !reflect.DeepEqual(gotReceipts, m.receipts) {
		t.Fatalf("receipts mismatch:\n got: %+v\nwant: %+v", gotReceipts, m.receipts)
	}
}

func TestSessionContextAndReceiptsStateMachine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		dir := t.TempDir()
		sm := &metaStateMachine{
			metaPath:     filepath.Join(dir, "meta.json"),
			receiptsPath: filepath.Join(dir, "receipts.jsonl"),
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}
