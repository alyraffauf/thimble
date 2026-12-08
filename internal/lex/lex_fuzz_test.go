package lex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atdata"

	"github.com/alyraffauf/thimble/internal/lex/tangled"
)

func seedCollections() []string {
	return []string{
		CollectionTicket,
		CollectionPatch,
		CollectionComment,
		CollectionRepoManifest,
		CollectionRepoDeclaration,
		"com.example.unknown",
	}
}

func FuzzValidateJSON(f *testing.F) {
	v, err := NewValidator()
	if err != nil {
		f.Fatalf("NewValidator: %v", err)
	}

	state := "open"
	sampleTicket, err := json.Marshal(&tangled.TrackTicket{
		LexiconTypeID: CollectionTicket,
		Title: &tangled.TrackTicket_Title{
			MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{
				LexiconTypeID: "org.tangled.markup.markdown#inline",
				Text:          "Fix bug",
			},
		},
		State:     &state,
		CreatedAt: "2026-01-01T00:00:00Z",
	})
	if err != nil {
		f.Fatalf("marshal sampleTicket: %v", err)
	}
	samplePatch, err := json.Marshal(&tangled.ReviewPatch{
		LexiconTypeID: CollectionPatch,
		Ticket:        "3k2a4b5c6d7e8",
		Base:          &tangled.GitOid{Oid: "0123456789abcdef0123456789abcdef01234567"},
		Head:          &tangled.GitOid{Oid: "abcdef0123456789abcdef0123456789abcdef01"},
		CreatedAt:     "2026-01-01T00:00:00Z",
	})
	if err != nil {
		f.Fatalf("marshal samplePatch: %v", err)
	}
	sampleComment, err := json.Marshal(&tangled.FeedComment{
		LexiconTypeID: CollectionComment,
		Subject: &tangled.FeedComment_Subject{
			RepoStrongRef: &comatproto.RepoStrongRef{
				LexiconTypeID: "com.atproto.repo.strongRef",
				Uri:           "at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.track.ticket/3k2a4b5c6d7e8",
				Cid:           makeCID("seed-comment"),
			},
		},
		Body: &tangled.FeedComment_Body{
			MarkupMarkdown: &tangled.MarkupMarkdown{
				LexiconTypeID: "org.tangled.markup.markdown",
				Text:          "Looks good!",
			},
		},
		CreatedAt: "2026-01-01T00:00:00Z",
	})
	if err != nil {
		f.Fatalf("marshal sampleComment: %v", err)
	}

	f.Add(uint8(0), sampleTicket)
	f.Add(uint8(1), samplePatch)
	f.Add(uint8(2), sampleComment)
	f.Add(uint8(2), []byte(`{"$type":"org.tangled.feed.comment","subject":{"uri":"at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.track.ticket/3k2a4b5c6d7e8","cid":"`+makeCID("legacy")+`"},"body":{"$type":"org.tangled.markup.markdown","text":"hi"},"createdAt":"2026-01-01T00:00:00Z"}`))
	// Open-union bodies with an unrecognized $type (including invalid UTF-8)
	// validate and decode to an empty union.
	f.Add(uint8(2), []byte(`{"$type":"org.tangled.feed.comment","subject":{"uri":"at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.track.ticket/3k2a4b5c6d7e8","cid":"`+makeCID("open-union")+`"},"body":{"$type":"`+"org.\x92angled.markup.markdown"+`","text":"hi"},"createdAt":"2026-01-01T00:00:00Z"}`))
	f.Add(uint8(2), []byte(`{"$type":"org.tangled.feed.comment","subject":{"uri":"at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.track.ticket/3k2a4b5c6d7e8","cid":"`+makeCID("open-union")+`"},"body":{"$type":"com.example.unknown","text":"hi"},"createdAt":"2026-01-01T00:00:00Z"}`))
	f.Add(uint8(0), []byte(`{}`))
	f.Add(uint8(5), []byte(`{}`))
	f.Add(uint8(0), []byte(`not json`))
	f.Add(uint8(4), []byte(`{"$type":"org.tangled.repo.declaration","repo":"did:plc:abcdefghijklmnopqrstuvwx","REPO":"did:plc:zzzzzzzzzzzzzzzzzzzzzzzz","createdAt":"2026-01-01T00:00:00Z"}`))
	f.Add(uint8(0), []byte(`{"$type":"org.tangled.track.ticket","title":{"$type":"org.tangled.markup.markdown#inline","text":"real","TEXT":"alias"},"targetBranch":"main","targetbranch":"evil","createdAt":"2026-01-01T00:00:00Z"}`))

	cols := seedCollections()
	f.Fuzz(func(t *testing.T, colIdx uint8, raw []byte) {
		col := cols[int(colIdx)%len(cols)]
		valErr := v.ValidateJSON(col, raw)
		dec, decErr := v.DecodeJSON(col, raw)

		// If ValidateJSON failed, DecodeJSON must also fail (both validate against schema).
		if valErr != nil && decErr == nil {
			t.Fatalf("ValidateJSON(%s) failed (%v) but DecodeJSON succeeded: %#v", col, valErr, dec)
		}
		if decErr == nil {
			assertExpectedType(t, col, dec)
			assertDecodedMatchesValidated(t, col, raw, dec)
		}
	})
}

// assertDecodedMatchesValidated checks that every field of the decoded struct
// carries the value found under the exact same key path in the validated
// input, so no unvalidated alias key can leak into the struct.
func assertDecodedMatchesValidated(t *testing.T, col string, raw []byte, dec any) {
	t.Helper()
	validated, err := atdata.UnmarshalJSON(raw)
	if err != nil {
		t.Fatalf("decoded input no longer parses: %v", err)
	}
	decodedJSON, err := json.Marshal(dec)
	if err != nil {
		// Open unions accept an unrecognized $type and decode it to an all-nil
		// union struct, which the generated MarshalJSON refuses to encode.
		// That is a valid record (consumers see no known variant), so only an
		// encode failure without such a union is a decoding bug.
		if hasEmptyUnion(reflect.ValueOf(dec)) {
			return
		}
		t.Fatalf("marshal decoded %T: %v", dec, err)
	}
	decoded, err := atdata.UnmarshalJSON(decodedJSON)
	if err != nil {
		t.Fatalf("decoded %T JSON does not parse: %v", dec, err)
	}
	assertSubset(t, "", decoded, normalizeLegacyRecord(col, validated))
}

// hasEmptyUnion reports whether v reaches a non-nil union struct (a struct
// made only of pointer variants) whose variants are all nil.
func hasEmptyUnion(v reflect.Value) bool {
	kind := v.Kind()
	if kind == reflect.Pointer || kind == reflect.Interface {
		return !v.IsNil() && hasEmptyUnion(v.Elem())
	}
	if kind == reflect.Slice || kind == reflect.Array {
		for i := range v.Len() {
			if hasEmptyUnion(v.Index(i)) {
				return true
			}
		}
		return false
	}
	if kind != reflect.Struct {
		return false
	}
	allNilPointers := v.NumField() > 0
	for i := range v.NumField() {
		f := v.Field(i)
		if f.Kind() != reflect.Pointer || !f.IsNil() {
			allNilPointers = false
		}
		if v.Type().Field(i).IsExported() && hasEmptyUnion(f) {
			return true
		}
	}
	return allNilPointers
}

func assertSubset(t *testing.T, path string, got, want any) {
	t.Helper()
	switch g := got.(type) {
	case map[string]any:
		w, ok := want.(map[string]any)
		if !ok {
			t.Fatalf("%s: decoded object, validated %T", path, want)
		}
		for k, gv := range g {
			wv, ok := w[k]
			if !ok {
				t.Fatalf("%s.%s: decoded field absent from validated input", path, k)
			}
			assertSubset(t, path+"."+k, gv, wv)
		}
	case []any:
		w, ok := want.([]any)
		if !ok || len(w) != len(g) {
			t.Fatalf("%s: decoded array %v, validated %v", path, g, want)
		}
		for i := range g {
			assertSubset(t, fmt.Sprintf("%s[%d]", path, i), g[i], w[i])
		}
	default:
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: decoded %#v, validated %#v", path, got, want)
		}
	}
}

func FuzzDecodeRecordCBOR(f *testing.F) {
	v, err := NewValidator()
	if err != nil {
		f.Fatalf("NewValidator: %v", err)
	}

	state := "open"
	ticket := &tangled.TrackTicket{
		LexiconTypeID: CollectionTicket,
		Title: &tangled.TrackTicket_Title{
			MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{
				LexiconTypeID: "org.tangled.markup.markdown#inline",
				Text:          "Fix bug",
			},
		},
		State:     &state,
		CreatedAt: "2026-01-01T00:00:00Z",
	}
	var ticketBuf bytes.Buffer
	_ = ticket.MarshalCBOR(&ticketBuf)

	patch := &tangled.ReviewPatch{
		LexiconTypeID: CollectionPatch,
		Ticket:        "3k2a4b5c6d7e8",
		Base:          &tangled.GitOid{Oid: "0123456789abcdef0123456789abcdef01234567"},
		Head:          &tangled.GitOid{Oid: "abcdef0123456789abcdef0123456789abcdef01"},
		CreatedAt:     "2026-01-01T00:00:00Z",
	}
	var patchBuf bytes.Buffer
	_ = patch.MarshalCBOR(&patchBuf)

	legacyMap := map[string]any{
		"$type": CollectionComment,
		"subject": map[string]any{
			"uri": "at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.track.ticket/3k2a4b5c6d7e8",
			"cid": makeCID("legacy-cbor"),
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "hello",
		},
		"createdAt": "2026-01-01T00:00:00Z",
	}
	legacyCBOR, _ := atdata.MarshalCBOR(legacyMap)

	f.Add(uint8(0), ticketBuf.Bytes())
	f.Add(uint8(1), patchBuf.Bytes())
	f.Add(uint8(2), legacyCBOR)
	f.Add(uint8(0), []byte{0xa0})
	f.Add(uint8(0), []byte{0xff, 0x00, 0x01})
	f.Add(uint8(5), ticketBuf.Bytes())

	cols := seedCollections()
	f.Fuzz(func(t *testing.T, colIdx uint8, raw []byte) {
		col := cols[int(colIdx)%len(cols)]
		rec, err := v.DecodeRecord(col, raw, nil)
		if err != nil {
			return
		}
		assertExpectedType(t, col, rec)
	})
}

func assertExpectedType(t *testing.T, col string, rec any) {
	t.Helper()
	switch col {
	case CollectionTicket:
		if _, ok := rec.(*tangled.TrackTicket); !ok {
			t.Fatalf("expected *tangled.TrackTicket, got %T", rec)
		}
	case CollectionPatch:
		if _, ok := rec.(*tangled.ReviewPatch); !ok {
			t.Fatalf("expected *tangled.ReviewPatch, got %T", rec)
		}
	case CollectionComment:
		if _, ok := rec.(*tangled.FeedComment); !ok {
			t.Fatalf("expected *tangled.FeedComment, got %T", rec)
		}
	case CollectionRepoManifest:
		if _, ok := rec.(*tangled.RepoManifest); !ok {
			t.Fatalf("expected *tangled.RepoManifest, got %T", rec)
		}
	case CollectionRepoDeclaration:
		if _, ok := rec.(*tangled.RepoDeclaration); !ok {
			t.Fatalf("expected *tangled.RepoDeclaration, got %T", rec)
		}
	default:
		t.Fatalf("unexpected success for unknown collection %q: %T", col, rec)
	}
}
