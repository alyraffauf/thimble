//go:build ignore

package main

import (
	"fmt"
	"os"

	cbg "github.com/whyrusleeping/cbor-gen"

	tangled "github.com/alyraffauf/thimble/internal/lex/tangled"
)

func main() {
	gen := cbg.Gen{
		MaxStringLength: 1_000_000,
		SortTypeNames:   true,
	}

	types := []any{
		tangled.EmbedCommit{},
		tangled.FeedComment{},
		tangled.GitOid{},
		tangled.LabelDefs_LabelToken{},
		tangled.MarkupEmbedImage{},
		tangled.MarkupEmbedVideo{},
		tangled.MarkupMarkdown{},
		tangled.MarkupMarkdown_Inline{},
		tangled.MarkupMarkdown_MentionRecord{},
		tangled.MarkupMarkdown_MentionUser{},
		tangled.RepoDeclaration{},
		tangled.RepoDefs_SourceExternal{},
		tangled.RepoDefs_SourceTangled{},
		tangled.RepoManifest{},
		tangled.RepoManifest_Declaration{},
		tangled.ReviewPatch{},
		tangled.ReviewPatch_Source{},
		tangled.TrackTicket{},
	}

	if err := gen.WriteMapEncodersToFile("internal/lex/tangled/cbor_gen.go", "tangled", types...); err != nil {
		fmt.Fprintf(os.Stderr, "cbor-gen failed: %v\n", err)
		os.Exit(1)
	}
}
