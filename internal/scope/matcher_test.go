package scope_test

import (
	"reflect"
	"testing"

	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
)

func TestExtractMentionsSkipsCodeAndEmails(t *testing.T) {
	md := &tangled.MarkupMarkdown{
		Text: "Hey @thimble.example.com, check `not @inline.example.com` and user@email.example.com.\n" +
			"```go\n// @fenced.example.com\n```\n" +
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
