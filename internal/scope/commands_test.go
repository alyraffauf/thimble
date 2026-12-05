package scope_test

import (
	"testing"

	"github.com/alyraffauf/thimble/internal/scope"
)

func TestParseMentionCommand(t *testing.T) {
	bots := []string{"thimble.aly.social"}
	cases := []struct {
		name string
		text string
		want scope.MentionCommand
	}{
		{"pause bare", "@thimble.aly.social pause", scope.CommandPause},
		{"pause slash and punct", "@thimble.aly.social /pause!", scope.CommandPause},
		{"resume bare", "@thimble.aly.social: resume.", scope.CommandResume},
		{"review bare", "@thimble.aly.social review", scope.CommandReview},
		{"review slash", "@thimble.aly.social /review", scope.CommandReview},
		{"review on own line", "Updated the patch.\n\n@thimble.aly.social review", scope.CommandReview},
		{"review with extra text ignored", "@thimble.aly.social /review focus on concurrency", scope.CommandNone},
		{"full alias", "@thimble.aly.social full", scope.CommandReview},
		{"walkthrough", "@thimble.aly.social walkthrough", scope.CommandWalkthrough},
		{"question containing pause", "@thimble.aly.social should we pause retries here?", scope.CommandNone},
		{"question containing resume", "@thimble.aly.social can you check resume behavior?", scope.CommandNone},
		{"other user pause ignored", "@alice.example.com pause", scope.CommandNone},
		{"fenced code ignored", "```\n@thimble.aly.social pause\n```\n@thimble.aly.social is this safe?", scope.CommandNone},
		{"four backtick fence containing triple backtick ignored", "````markdown\n```\n@thimble.aly.social pause\n````", scope.CommandNone},
		{"blockquote mention ignored", "> @thimble.aly.social pause", scope.CommandNone},
		{"indented code block spaces ignored", "    @thimble.aly.social pause", scope.CommandNone},
		{"indented code block tab ignored", "\t@thimble.aly.social pause", scope.CommandNone},
		{"mid-line mention ignored", "Please ask @thimble.aly.social review", scope.CommandNone},
		{"plain question", "@thimble.aly.social why did this fail?", scope.CommandNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := scope.ParseMentionCommand(tc.text, bots); got != tc.want {
				t.Fatalf("ParseMentionCommand(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}
