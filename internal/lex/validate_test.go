package lex_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
)

func TestValidatorAcceptsValidRecordsJSONAndCBOR(t *testing.T) {
	v, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("NewValidator() error = %v", err)
	}

	state := "open"
	targetBranch := "main"
	ticket := &tangled.TrackTicket{
		LexiconTypeID: lex.CollectionTicket,
		Title: &tangled.TrackTicket_Title{
			MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{
				LexiconTypeID: "org.tangled.markup.markdown#inline",
				Text:          "Fix nil dereference in parser",
			},
		},
		Body: &tangled.TrackTicket_Body{
			MarkupMarkdown: &tangled.MarkupMarkdown{
				LexiconTypeID: "org.tangled.markup.markdown",
				Text:          "Please review @thimble.example.com",
				Mentions: []*tangled.MarkupMarkdown_Mentions_Elem{
					{
						MarkupMarkdown_MentionUser: &tangled.MarkupMarkdown_MentionUser{
							LexiconTypeID: "org.tangled.markup.markdown#mentionUser",
							Handle:        "thimble.example.com",
							Did:           "did:plc:ewvi7nxzyoun6zhxrhs64oiz",
						},
					},
				},
			},
		},
		State:        &state,
		TargetBranch: &targetBranch,
		CreatedAt:    "2026-12-04T20:00:00Z",
	}

	rawJSON, err := json.Marshal(ticket)
	if err != nil {
		t.Fatalf("json.Marshal(ticket) error = %v", err)
	}
	decodedJSON, err := v.DecodeJSON(lex.CollectionTicket, rawJSON)
	if err != nil {
		t.Fatalf("DecodeJSON(ticket) error = %v", err)
	}
	gotTicket, ok := decodedJSON.(*tangled.TrackTicket)
	if !ok {
		t.Fatalf("decoded JSON type = %T, want *tangled.TrackTicket", decodedJSON)
	}
	if gotTicket.TargetBranch == nil || *gotTicket.TargetBranch != "main" {
		t.Fatalf("got TargetBranch = %v, want main", gotTicket.TargetBranch)
	}

	var cborBuf bytes.Buffer
	if err := ticket.MarshalCBOR(&cborBuf); err != nil {
		t.Fatalf("ticket.MarshalCBOR error = %v", err)
	}
	decodedCBOR, err := v.DecodeRecord(lex.CollectionTicket, cborBuf.Bytes(), nil)
	if err != nil {
		t.Fatalf("DecodeRecord(cbor) error = %v", err)
	}
	gotCBOR := decodedCBOR.(*tangled.TrackTicket)
	if gotCBOR.Title.MarkupMarkdown_Inline.Text != "Fix nil dereference in parser" {
		t.Fatalf("got title = %q", gotCBOR.Title.MarkupMarkdown_Inline.Text)
	}

	patchJSON := []byte(`{
		"$type": "org.tangled.review.patch",
		"ticket": "3lf4abcd12345",
		"base": {"oid": "0123456789abcdef0123456789abcdef01234567"},
		"head": {"oid": "fedcba9876543210fedcba9876543210fedcba98"},
		"source": {"repo": "did:plc:ewvi7nxzyoun6zhxrhs64oiz", "branch": "fix-parser"},
		"createdAt": "2026-12-04T20:01:00Z"
	}`)
	decodedPatch, err := v.DecodeJSON(lex.CollectionPatch, patchJSON)
	if err != nil {
		t.Fatalf("DecodeJSON(patch) error = %v", err)
	}
	if decodedPatch.(*tangled.ReviewPatch).Ticket != "3lf4abcd12345" {
		t.Fatalf("unexpected patch ticket rkey")
	}

	commentJSON := []byte(`{
		"$type": "org.tangled.feed.comment",
		"subject": {
			"$type": "com.atproto.repo.strongRef",
			"uri": "at://did:plc:ewvi7nxzyoun6zhxrhs64oiz/org.tangled.track.ticket/3lf4abcd12345",
			"cid": "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
		},
		"body": {
			"$type": "org.tangled.markup.markdown",
			"text": "@thimble.example.com please check error handling"
		},
		"createdAt": "2026-12-04T20:02:00Z"
	}`)
	if _, err := v.DecodeJSON(lex.CollectionComment, commentJSON); err != nil {
		t.Fatalf("DecodeJSON(comment) error = %v", err)
	}

	manifestJSON := []byte(`{
		"$type": "org.tangled.repo.manifest",
		"declaration": {
			"owner": "did:plc:ewvi7nxzyoun6zhxrhs64oiz",
			"name": "thimble"
		},
		"visibility": "public",
		"createdAt": "2026-12-04T20:00:00Z"
	}`)
	if _, err := v.DecodeJSON(lex.CollectionRepoManifest, manifestJSON); err != nil {
		t.Fatalf("DecodeJSON(manifest) error = %v", err)
	}
}

func TestValidatorRejectsInvalidRecords(t *testing.T) {
	v, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("NewValidator() error = %v", err)
	}

	cases := []struct {
		name       string
		collection string
		payload    string
		wantErr    error
	}{
		{
			name:       "ticket missing required state",
			collection: lex.CollectionTicket,
			payload:    `{"$type":"org.tangled.track.ticket","title":{"$type":"org.tangled.markup.markdown#inline","text":"hi"},"createdAt":"2026-12-04T20:00:00Z"}`,
			wantErr:    lex.ErrInvalidRecord,
		},
		{
			name:       "ticket invalid enum state",
			collection: lex.CollectionTicket,
			payload:    `{"$type":"org.tangled.track.ticket","title":{"$type":"org.tangled.markup.markdown#inline","text":"hi"},"state":"bogus","createdAt":"2026-12-04T20:00:00Z"}`,
			wantErr:    lex.ErrInvalidRecord,
		},
		{
			name:       "patch short oid",
			collection: lex.CollectionPatch,
			payload:    `{"$type":"org.tangled.review.patch","ticket":"abc","base":{"oid":"short"},"head":{"oid":"0123456789abcdef0123456789abcdef01234567"},"createdAt":"2026-12-04T20:00:00Z"}`,
			wantErr:    lex.ErrInvalidRecord,
		},
		{
			name:       "manifest invalid owner did",
			collection: lex.CollectionRepoManifest,
			payload:    `{"$type":"org.tangled.repo.manifest","declaration":{"owner":"not-a-did","name":"repo"},"createdAt":"2026-12-04T20:00:00Z"}`,
			wantErr:    lex.ErrInvalidRecord,
		},
		{
			name:       "unknown collection",
			collection: "org.tangled.nonexistent.record",
			payload:    `{"$type":"org.tangled.nonexistent.record"}`,
			wantErr:    lex.ErrUnknownCollection,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.DecodeJSON(tc.collection, []byte(tc.payload))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("DecodeJSON(%s) error = %v, want %v", tc.collection, err, tc.wantErr)
			}
		})
	}
}

func TestValidatorNormalizesCommentSubjectWithoutType(t *testing.T) {
	v, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("NewValidator() error = %v", err)
	}

	commentJSON := []byte(`{
		"$type": "org.tangled.feed.comment",
		"subject": {
			"uri": "at://did:plc:364qcomt6pypba3wramcl25o/org.tangled.track.ticket/142",
			"cid": "bafyreidf2xoxycyhjbslzp75gymsi4s7yqsgwmh7w7o7effenjlx2ly4ka"
		},
		"body": {
			"$type": "org.tangled.markup.markdown",
			"text": "@thimble.aly.social check this"
		},
		"createdAt": "2026-12-04T22:47:07Z"
	}`)

	decoded, err := v.DecodeJSON(lex.CollectionComment, commentJSON)
	if err != nil {
		t.Fatalf("DecodeJSON(comment without subject $type) error = %v", err)
	}
	comment, ok := decoded.(*tangled.FeedComment)
	if !ok || comment.Subject == nil || comment.Subject.RepoStrongRef == nil {
		t.Fatalf("decoded comment missing RepoStrongRef: %#v", decoded)
	}
	if comment.Subject.RepoStrongRef.Uri != "at://did:plc:364qcomt6pypba3wramcl25o/org.tangled.track.ticket/142" {
		t.Fatalf("unexpected subject URI: %q", comment.Subject.RepoStrongRef.Uri)
	}
}
