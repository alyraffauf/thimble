package lexicons

import "embed"

// FS holds the vendored upstream ATProto and Tangled lexicon JSON schemas.
//
//go:embed com org
var FS embed.FS
