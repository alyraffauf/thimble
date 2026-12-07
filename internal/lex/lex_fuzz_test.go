package lex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/alyraffauf/thimble/internal/lex/tangled"
	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atdata"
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
	sampleTicket, _ := json.Marshal(&tangled.TrackTicket{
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
	samplePatch, _ := json.Marshal(&tangled.ReviewPatch{
		LexiconTypeID: CollectionPatch,
		Ticket:        "3k2a4b5c6d7e8",
		Base:          &tangled.GitOid{Oid: "0123456789abcdef0123456789abcdef01234567"},
		Head:          &tangled.GitOid{Oid: "abcdef0123456789abcdef0123456789abcdef01"},
		CreatedAt:     "2026-01-01T00:00:00Z",
	})
	sampleComment, _ := json.Marshal(&tangled.FeedComment{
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

	f.Add(uint8(0), sampleTicket)
	f.Add(uint8(1), samplePatch)
	f.Add(uint8(2), sampleComment)
	f.Add(uint8(2), []byte(`{"$type":"org.tangled.feed.comment","subject":{"uri":"at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.track.ticket/3k2a4b5c6d7e8","cid":"`+makeCID("legacy")+`"},"body":{"$type":"org.tangled.markup.markdown","text":"hi"},"createdAt":"2026-01-01T00:00:00Z"}`))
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
		t.Fatalf("marshal decoded %T: %v", dec, err)
	}
	decoded, err := atdata.UnmarshalJSON(decodedJSON)
	if err != nil {
		t.Fatalf("decoded %T JSON does not parse: %v", dec, err)
	}
	assertSubset(t, "", decoded, normalizeLegacyRecord(col, validated))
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
