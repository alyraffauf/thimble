package lex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	cbg "github.com/whyrusleeping/cbor-gen"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/lex/tangled"
)

func mustValidator(tb testing.TB) *Validator {
	tb.Helper()
	v, err := NewValidator()
	if err != nil {
		tb.Fatalf("NewValidator(): %v", err)
	}
	return v
}

func makeCID(seed string) string {
	mh, err := multihash.Sum([]byte(seed), multihash.SHA2_256, -1)
	if err != nil {
		panic(err)
	}
	return cid.NewCidV1(cid.DagCBOR, mh).String()
}

// --- Independent constructive valid record generators ---

func genDID(t *rapid.T, label string) string {
	return "did:plc:" + rapid.StringMatching(`[a-z2-7]{24}`).Draw(t, label)
}

func genHandle(t *rapid.T, label string) string {
	a := rapid.StringMatching(`[a-z][a-z0-9]{1,6}`).Draw(t, label+"_a")
	b := rapid.StringMatching(`[a-z]{2,5}`).Draw(t, label+"_b")
	return a + "." + b
}

func genRKey(t *rapid.T, label string) string {
	return rapid.StringMatching(`[a-z2-7]{13}`).Draw(t, label)
}

func genDatetime(t *rapid.T, label string) string {
	sec := rapid.Int64Range(1700000000, 1800000000).Draw(t, label)
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

func genGitOID(t *rapid.T, label string) string {
	n := rapid.SampledFrom([]int{40, 64}).Draw(t, label+"_len")
	return rapid.StringMatching(fmt.Sprintf(`[0-9a-f]{%d}`, n)).Draw(t, label)
}

func genATURI(t *rapid.T, label, collection string) string {
	return fmt.Sprintf("at://%s/%s/%s", genDID(t, label+"_did"), collection, genRKey(t, label+"_rkey"))
}

func genStrongRef(t *rapid.T, label, collection string) *comatproto.RepoStrongRef {
	return &comatproto.RepoStrongRef{
		LexiconTypeID: "com.atproto.repo.strongRef",
		Uri:           genATURI(t, label+"_uri", collection),
		Cid:           makeCID(rapid.StringMatching(`[a-z0-9]{4,16}`).Draw(t, label+"_cidseed")),
	}
}

func genMarkupMarkdown(t *rapid.T, label string) *tangled.MarkupMarkdown {
	text := rapid.StringMatching(`[a-zA-Z0-9 .,#@_\-\n]{0,80}`).Draw(t, label+"_text")
	var mentions []*tangled.MarkupMarkdown_Mentions_Elem
	nMentions := rapid.IntRange(0, 2).Draw(t, label+"_nmentions")
	for i := range nMentions {
		if rapid.Bool().Draw(t, fmt.Sprintf("%s_muser_%d", label, i)) {
			mentions = append(mentions, &tangled.MarkupMarkdown_Mentions_Elem{
				MarkupMarkdown_MentionUser: &tangled.MarkupMarkdown_MentionUser{
					LexiconTypeID: "org.tangled.markup.markdown#mentionUser",
					Did:           genDID(t, fmt.Sprintf("%s_mdid_%d", label, i)),
					Handle:        genHandle(t, fmt.Sprintf("%s_mh_%d", label, i)),
				},
			})
		} else {
			mentions = append(mentions, &tangled.MarkupMarkdown_Mentions_Elem{
				MarkupMarkdown_MentionRecord: &tangled.MarkupMarkdown_MentionRecord{
					LexiconTypeID: "org.tangled.markup.markdown#mentionRecord",
					Label:         rapid.StringMatching(`[0-9]{1,5}`).Draw(t, fmt.Sprintf("%s_mlbl_%d", label, i)),
					Record:        genStrongRef(t, fmt.Sprintf("%s_mref_%d", label, i), CollectionTicket),
				},
			})
		}
	}
	return &tangled.MarkupMarkdown{
		LexiconTypeID: "org.tangled.markup.markdown",
		Text:          text,
		Mentions:      mentions,
	}
}

func genValidTrackTicket(t *rapid.T) *tangled.TrackTicket {
	state := rapid.SampledFrom([]string{"open", "closed", "completed"}).Draw(t, "ticket_state")
	rec := &tangled.TrackTicket{
		LexiconTypeID: CollectionTicket,
		Title: &tangled.TrackTicket_Title{
			MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{
				LexiconTypeID: "org.tangled.markup.markdown#inline",
				Text:          rapid.StringMatching(`[a-zA-Z0-9 _:-]{1,40}`).Draw(t, "ticket_title"),
			},
		},
		State:     &state,
		CreatedAt: genDatetime(t, "ticket_created"),
	}
	if rapid.Bool().Draw(t, "ticket_has_body") {
		rec.Body = &tangled.TrackTicket_Body{
			MarkupMarkdown: genMarkupMarkdown(t, "ticket_body"),
		}
	}
	if rapid.Bool().Draw(t, "ticket_has_branch") {
		br := rapid.StringMatching(`[a-z][a-z0-9/_-]{0,30}`).Draw(t, "ticket_branch")
		rec.TargetBranch = &br
	}
	nAssignees := rapid.IntRange(0, 2).Draw(t, "ticket_nassignees")
	if nAssignees > 0 {
		rec.Assignees = make([]string, nAssignees)
		for i := range rec.Assignees {
			rec.Assignees[i] = genDID(t, fmt.Sprintf("ticket_assignee_%d", i))
		}
	}
	return rec
}

func genValidReviewPatch(t *rapid.T) *tangled.ReviewPatch {
	rec := &tangled.ReviewPatch{
		LexiconTypeID: CollectionPatch,
		Ticket:        genRKey(t, "patch_ticket"),
		Base:          &tangled.GitOid{Oid: genGitOID(t, "patch_base")},
		Head:          &tangled.GitOid{Oid: genGitOID(t, "patch_head")},
		CreatedAt:     genDatetime(t, "patch_created"),
	}
	if rapid.Bool().Draw(t, "patch_has_source") {
		rec.Source = &tangled.ReviewPatch_Source{
			Repo:   genDID(t, "patch_src_repo"),
			Branch: rapid.StringMatching(`[a-z][a-z0-9/_-]{0,30}`).Draw(t, "patch_src_branch"),
		}
	}
	return rec
}

func genValidFeedComment(t *rapid.T) *tangled.FeedComment {
	rec := &tangled.FeedComment{
		LexiconTypeID: CollectionComment,
		Subject: &tangled.FeedComment_Subject{
			RepoStrongRef: genStrongRef(t, "comment_subj", CollectionTicket),
		},
		Body: &tangled.FeedComment_Body{
			MarkupMarkdown: genMarkupMarkdown(t, "comment_body"),
		},
		CreatedAt: genDatetime(t, "comment_created"),
	}
	if rapid.Bool().Draw(t, "comment_has_reply") {
		rec.ReplyTo = genStrongRef(t, "comment_reply", CollectionComment)
	}
	return rec
}

func genValidRepoManifest(t *rapid.T) *tangled.RepoManifest {
	rec := &tangled.RepoManifest{
		LexiconTypeID: CollectionRepoManifest,
		Declaration: &tangled.RepoManifest_Declaration{
			Owner: genDID(t, "manifest_owner"),
			Name:  rapid.StringMatching(`[a-z][a-z0-9_-]{1,12}`).Draw(t, "manifest_name"),
		},
		CreatedAt: genDatetime(t, "manifest_created"),
	}
	if rapid.Bool().Draw(t, "manifest_has_vis") {
		vis := rapid.SampledFrom([]string{"public", "private"}).Draw(t, "manifest_vis")
		rec.Visibility = &vis
	}
	if rapid.Bool().Draw(t, "manifest_has_desc") {
		desc := rapid.StringMatching(`[a-zA-Z0-9 .-]{1,40}`).Draw(t, "manifest_desc")
		rec.Description = &desc
	}
	return rec
}

func genValidRepoDeclaration(t *rapid.T) *tangled.RepoDeclaration {
	return &tangled.RepoDeclaration{
		LexiconTypeID: CollectionRepoDeclaration,
		Repo:          genDID(t, "decl_repo"),
		CreatedAt:     genDatetime(t, "decl_created"),
	}
}

func genValidRecord(t *rapid.T) (string, cbg.CBORMarshaler) {
	col := rapid.SampledFrom([]string{
		CollectionTicket,
		CollectionPatch,
		CollectionComment,
		CollectionRepoManifest,
		CollectionRepoDeclaration,
	}).Draw(t, "collection")
	switch col {
	case CollectionTicket:
		return col, genValidTrackTicket(t)
	case CollectionPatch:
		return col, genValidReviewPatch(t)
	case CollectionComment:
		return col, genValidFeedComment(t)
	case CollectionRepoManifest:
		return col, genValidRepoManifest(t)
	default:
		return col, genValidRepoDeclaration(t)
	}
}

func marshalStructToJSONAndCBOR(t *rapid.T, rec cbg.CBORMarshaler) ([]byte, map[string]any, []byte) {
	t.Helper()
	jsonBytes, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(jsonBytes, &m); err != nil {
		t.Fatalf("json.Unmarshal map: %v", err)
	}
	var buf bytes.Buffer
	if err := rec.MarshalCBOR(&buf); err != nil {
		t.Fatalf("MarshalCBOR: %v", err)
	}
	return jsonBytes, m, buf.Bytes()
}

func TestPropValidRecordsJSONAndCBORRoundTripEquivalence(t *testing.T) {
	v := mustValidator(t)

	rapid.Check(t, func(t *rapid.T) {
		col, orig := genValidRecord(t)

		jsonBytes, jsonMap, cborBytes := marshalStructToJSONAndCBOR(t, orig)

		// 1. ValidateJSON accepts valid record.
		if err := v.ValidateJSON(col, jsonBytes); err != nil {
			t.Fatalf("ValidateJSON(%s) failed on valid record: %v\njson=%s", col, err, jsonBytes)
		}

		// 2. DecodeJSON succeeds.
		fromJSON, err := v.DecodeJSON(col, jsonBytes)
		if err != nil {
			t.Fatalf("DecodeJSON(%s) failed: %v", col, err)
		}

		// 3. DecodeRecord via JSON map succeeds and equals DecodeJSON.
		fromMap, err := v.DecodeRecord(col, nil, jsonMap)
		if err != nil {
			t.Fatalf("DecodeRecord(%s, map) failed: %v", col, err)
		}

		// 4. DecodeRecord via DAG-CBOR succeeds and equals DecodeJSON.
		fromCBOR, err := v.DecodeRecord(col, cborBytes, nil)
		if err != nil {
			t.Fatalf("DecodeRecord(%s, cbor) failed: %v", col, err)
		}

		// Canonical JSON comparison (handles nil vs empty slices / pointer normalization cleanly).
		jOrig, _ := json.Marshal(orig)
		jFromJSON, _ := json.Marshal(fromJSON)
		jFromMap, _ := json.Marshal(fromMap)
		jFromCBOR, _ := json.Marshal(fromCBOR)

		if !bytes.Equal(jFromJSON, jOrig) {
			t.Fatalf("DecodeJSON mismatch:\n got:  %s\n want: %s", jFromJSON, jOrig)
		}
		if !bytes.Equal(jFromMap, jFromJSON) {
			t.Fatalf("DecodeRecord(map) != DecodeJSON:\n map:  %s\n json: %s", jFromMap, jFromJSON)
		}
		if !bytes.Equal(jFromCBOR, jFromJSON) {
			t.Fatalf("DecodeRecord(cbor) != DecodeJSON:\n cbor: %s\n json: %s", jFromCBOR, jFromJSON)
		}

		// 5. CBOR is preferred over recordMap when both are provided.
		badMap := map[string]any{"$type": "wrong.type"}
		fromCBORPreferred, err := v.DecodeRecord(col, cborBytes, badMap)
		if err != nil {
			t.Fatalf("DecodeRecord should prefer CBOR over badMap, got err: %v", err)
		}
		jPref, _ := json.Marshal(fromCBORPreferred)
		if !bytes.Equal(jPref, jFromCBOR) {
			t.Fatalf("CBOR-preferred decode mismatch")
		}

		// 6. Empty payload (nil CBOR + nil map) is rejected with ErrInvalidRecord.
		if _, err := v.DecodeRecord(col, nil, nil); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("DecodeRecord(nil, nil) err = %v, want ErrInvalidRecord", err)
		}
	})
}

func TestPropLegacyFeedCommentWithoutSubjectType(t *testing.T) {
	v := mustValidator(t)

	rapid.Check(t, func(t *rapid.T) {
		orig := genValidFeedComment(t)
		jsonBytes, jsonMap, _ := marshalStructToJSONAndCBOR(t, orig)

		// Remove $type from subject to simulate legacy Tangled clients.
		subjMap, ok := jsonMap["subject"].(map[string]any)
		if !ok {
			t.Fatalf("expected subject to be map[string]any, got %T", jsonMap["subject"])
		}
		delete(subjMap, "$type")

		legacyJSON, err := json.Marshal(jsonMap)
		if err != nil {
			t.Fatalf("marshal legacy json: %v", err)
		}
		atMap, err := atdata.UnmarshalJSON(legacyJSON)
		if err != nil {
			t.Fatalf("atdata.UnmarshalJSON: %v", err)
		}
		legacyCBOR, err := atdata.MarshalCBOR(atMap)
		if err != nil {
			t.Fatalf("atdata.MarshalCBOR: %v", err)
		}

		if err = v.ValidateJSON(CollectionComment, legacyJSON); err != nil {
			t.Fatalf("ValidateJSON rejected legacy comment: %v", err)
		}
		decMap, err := v.DecodeRecord(CollectionComment, nil, jsonMap)
		if err != nil {
			t.Fatalf("DecodeRecord(map) rejected legacy comment: %v", err)
		}
		decCBOR, err := v.DecodeRecord(CollectionComment, legacyCBOR, nil)
		if err != nil {
			t.Fatalf("DecodeRecord(cbor) rejected legacy comment: %v", err)
		}
		decOrig, err := v.DecodeJSON(CollectionComment, jsonBytes)
		if err != nil {
			t.Fatalf("DecodeJSON(orig) failed: %v", err)
		}

		// Caller's input map MUST NOT be mutated.
		if _, mutated := subjMap["$type"]; mutated {
			t.Fatalf("DecodeRecord mutated caller's subject map by inserting $type")
		}

		jOrig, _ := json.Marshal(decOrig)
		jMap, _ := json.Marshal(decMap)
		jCBOR, _ := json.Marshal(decCBOR)
		if !bytes.Equal(jMap, jOrig) || !bytes.Equal(jCBOR, jOrig) {
			t.Fatalf("legacy comment decode diverged:\n orig: %s\n map:  %s\n cbor: %s", jOrig, jMap, jCBOR)
		}
	})
}

// stringField addresses a string-valued key inside a decoded JSON object.
type stringField struct {
	obj map[string]any
	key string
}

func collectStringFields(v any, out *[]stringField) {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if _, ok := v[k].(string); ok {
				*out = append(*out, stringField{obj: v, key: k})
			} else {
				collectStringFields(v[k], out)
			}
		}
	case []any:
		for _, e := range v {
			collectStringFields(e, out)
		}
	}
}

// genCaseVariant flips the case of at least one ASCII letter in key.
func genCaseVariant(t *rapid.T, key string) string {
	var letters []int
	for i := range len(key) {
		if c := key[i] | 0x20; 'a' <= c && c <= 'z' {
			letters = append(letters, i)
		}
	}
	flips := rapid.SliceOfNDistinct(rapid.SampledFrom(letters), 1, -1, rapid.ID[int]).Draw(t, "flips")
	b := []byte(key)
	for _, i := range flips {
		b[i] ^= 0x20
	}
	return string(b)
}

// Schema validation matches keys exactly, so decoding must ignore keys that
// differ from a schema field only by case instead of letting them override
// the validated value, at the top level and inside nested objects.
func TestPropCaseVariantKeyAliasesIgnored(t *testing.T) {
	v := mustValidator(t)

	rapid.Check(t, func(t *rapid.T) {
		col, orig := genValidRecord(t)
		_, jsonMap, _ := marshalStructToJSONAndCBOR(t, orig)
		want, _ := json.Marshal(orig)

		var fields []stringField
		collectStringFields(jsonMap, &fields)
		for i := range rapid.IntRange(1, 4).Draw(t, "n_aliases") {
			f := rapid.SampledFrom(fields).Draw(t, fmt.Sprintf("alias_field_%d", i))
			alias := genCaseVariant(t, f.key)
			if _, exists := f.obj[alias]; !exists {
				val, ok := f.obj[f.key].(string)
				if !ok {
					t.Fatalf("expected string for key %q, got %T", f.key, f.obj[f.key])
				}
				f.obj[alias] = "alias-" + val
			}
		}

		mutated, err := json.Marshal(jsonMap)
		if err != nil {
			t.Fatalf("marshal aliased json: %v", err)
		}
		atMap, err := atdata.UnmarshalJSON(mutated)
		if err != nil {
			t.Fatalf("atdata.UnmarshalJSON: %v", err)
		}
		mutatedCBOR, err := atdata.MarshalCBOR(atMap)
		if err != nil {
			t.Fatalf("atdata.MarshalCBOR: %v", err)
		}

		for _, path := range []struct {
			name   string
			decode func() (any, error)
		}{
			{"json", func() (any, error) { return v.DecodeJSON(col, mutated) }},
			{"map", func() (any, error) { return v.DecodeRecord(col, nil, jsonMap) }},
			{"cbor", func() (any, error) { return v.DecodeRecord(col, mutatedCBOR, nil) }},
		} {
			got, err := path.decode()
			if err != nil {
				t.Fatalf("%s decode of aliased %s failed: %v\ninput=%s", path.name, col, err, mutated)
			}
			if j, _ := json.Marshal(got); !bytes.Equal(j, want) {
				t.Fatalf("%s decode honored a case-variant alias:\n got:  %s\n want: %s\ninput=%s", path.name, j, want, mutated)
			}
		}
	})
}

func TestPropSingleDefectMutationsRejected(t *testing.T) {
	v := mustValidator(t)

	rapid.Check(t, func(t *rapid.T) {
		col := rapid.SampledFrom([]string{CollectionTicket, CollectionPatch, CollectionComment}).Draw(t, "defect_col")

		var orig cbg.CBORMarshaler
		switch col {
		case CollectionTicket:
			orig = genValidTrackTicket(t)
		case CollectionPatch:
			orig = genValidReviewPatch(t)
		case CollectionComment:
			orig = genValidFeedComment(t)
		}
		_, m, _ := marshalStructToJSONAndCBOR(t, orig)

		var desc string
		switch col {
		case CollectionTicket:
			switch rapid.IntRange(0, 9).Draw(t, "ticket_defect") {
			case 0:
				m["$type"] = "org.tangled.review.patch"
				desc = "wrong $type"
			case 1:
				delete(m, "title")
				desc = "missing title"
			case 2:
				delete(m, "state")
				desc = "missing state"
			case 3:
				m["state"] = "merged"
				desc = "invalid state enum"
			case 4:
				delete(m, "createdAt")
				desc = "missing createdAt"
			case 5:
				m["createdAt"] = "not-a-datetime"
				desc = "bad createdAt"
			case 6:
				m["assignees"] = []any{"alice.bsky.social"}
				desc = "handle in assignees"
			case 7:
				m["targetBranch"] = strings.Repeat("a", 245)
				desc = "targetBranch > 244"
			case 8:
				m["title"] = map[string]any{"$type": "org.tangled.markup.markdown#inline"}
				desc = "missing title.text"
			case 9:
				m["title"] = "plain string instead of union"
				desc = "wrong title type"
			}

		case CollectionPatch:
			switch rapid.IntRange(0, 9).Draw(t, "patch_defect") {
			case 0:
				m["$type"] = "org.tangled.track.ticket"
				desc = "wrong $type"
			case 1:
				delete(m, "ticket")
				desc = "missing ticket"
			case 2:
				m["ticket"] = "bad/rkey/with/slash"
				desc = "invalid ticket rkey"
			case 3:
				delete(m, "base")
				desc = "missing base"
			case 4:
				m["base"] = map[string]any{"oid": "deadbeef"}
				desc = "base.oid < 40 chars"
			case 5:
				m["head"] = map[string]any{"oid": strings.Repeat("a", 65)}
				desc = "head.oid > 64 chars"
			case 6:
				delete(m, "createdAt")
				desc = "missing createdAt"
			case 7:
				m["createdAt"] = "2026-99-99"
				desc = "bad createdAt"
			case 8:
				m["source"] = map[string]any{"repo": "alice.bsky.social", "branch": "main"}
				desc = "handle in source.repo"
			case 9:
				m["source"] = map[string]any{"repo": genDID(t, "d_src"), "branch": strings.Repeat("b", 245)}
				desc = "source.branch > 244"
			}

		case CollectionComment:
			switch rapid.IntRange(0, 9).Draw(t, "comment_defect") {
			case 0:
				m["$type"] = "org.tangled.track.ticket"
				desc = "wrong $type"
			case 1:
				delete(m, "subject")
				desc = "missing subject"
			case 2:
				m["subject"] = map[string]any{"$type": "com.atproto.repo.strongRef", "uri": "https://not-at-uri", "cid": makeCID("x")}
				desc = "bad subject.uri"
			case 3:
				m["subject"] = map[string]any{"$type": "com.atproto.repo.strongRef", "uri": genATURI(t, "d_u", CollectionTicket), "cid": "not-a-cid"}
				desc = "bad subject.cid"
			case 4:
				delete(m, "body")
				desc = "missing body"
			case 5:
				m["body"] = map[string]any{"$type": "org.tangled.markup.markdown"}
				desc = "missing body.text"
			case 6:
				m["body"] = "not an object"
				desc = "wrong body type"
			case 7:
				delete(m, "createdAt")
				desc = "missing createdAt"
			case 8:
				m["createdAt"] = "yesterday"
				desc = "bad createdAt"
			case 9:
				m["replyTo"] = map[string]any{"uri": "bad", "cid": "bad"}
				desc = "bad replyTo"
			}
		}

		badJSON, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal bad map: %v", err)
		}

		if err := v.ValidateJSON(col, badJSON); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("ValidateJSON(%s) accepted defect (%s): err=%v\njson=%s", col, desc, err, badJSON)
		}
		if _, err := v.DecodeRecord(col, nil, m); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("DecodeRecord(%s, map) accepted defect (%s): err=%v", col, desc, err)
		}
	})
}

func TestPropWatchedAndUnknownCollections(t *testing.T) {
	v := mustValidator(t)

	watched := WatchedCollections()
	wantWatched := []string{CollectionTicket, CollectionPatch, CollectionComment}
	if !reflect.DeepEqual(watched, wantWatched) {
		t.Fatalf("WatchedCollections() = %v, want %v", watched, wantWatched)
	}
	for _, col := range watched {
		// Empty JSON object must fail with ErrInvalidRecord, NOT ErrUnknownCollection.
		if err := v.ValidateJSON(col, []byte(`{}`)); errors.Is(err, ErrUnknownCollection) {
			t.Fatalf("WatchedCollection %q returned ErrUnknownCollection", col)
		}
	}

	rapid.Check(t, func(t *rapid.T) {
		unknown := rapid.StringMatching(`com\.[a-z]{2,8}\.[a-z]{2,8}\.[a-z]{2,8}`).Draw(t, "unknown_nsid")
		if err := v.ValidateJSON(unknown, []byte(`{}`)); !errors.Is(err, ErrUnknownCollection) {
			t.Fatalf("ValidateJSON(%q) err = %v, want ErrUnknownCollection", unknown, err)
		}
		if _, err := v.DecodeJSON(unknown, []byte(`{}`)); !errors.Is(err, ErrUnknownCollection) {
			t.Fatalf("DecodeJSON(%q) err = %v, want ErrUnknownCollection", unknown, err)
		}
		if _, err := v.DecodeRecord(unknown, nil, map[string]any{}); !errors.Is(err, ErrUnknownCollection) {
			t.Fatalf("DecodeRecord(%q) err = %v, want ErrUnknownCollection", unknown, err)
		}
	})
}
