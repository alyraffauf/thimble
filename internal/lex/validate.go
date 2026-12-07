package lex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/lexicons"
	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/bluesky-social/indigo/atproto/lexicon"
	cbg "github.com/whyrusleeping/cbor-gen"
)

const (
	CollectionTicket          = "org.tangled.track.ticket"
	CollectionPatch           = "org.tangled.review.patch"
	CollectionComment         = "org.tangled.feed.comment"
	CollectionRepoManifest    = "org.tangled.repo.manifest"
	CollectionRepoDeclaration = "org.tangled.repo.declaration"
)

// WatchedCollections returns the Tangled ATProto record collections subscribed
// to on Jetstream by default.
func WatchedCollections() []string {
	return []string{
		CollectionTicket,
		CollectionPatch,
		CollectionComment,
	}
}

var (
	// ErrInvalidRecord indicates a record failed ATProto data model or lexicon
	// schema validation.
	ErrInvalidRecord = errors.New("invalid lexicon record")
	// ErrUnknownCollection indicates a record collection is not handled by the
	// validator.
	ErrUnknownCollection = errors.New("unknown lexicon collection")
)

// Validator validates untrusted ATProto records against the embedded upstream
// Tangled lexicon schemas before decoding them into generated Go structs.
type Validator struct {
	catalog *lexicon.BaseCatalog
	flags   lexicon.ValidateFlags
}

// NewValidator loads the embedded upstream lexicon JSON files into an indigo
// schema catalog.
func NewValidator() (*Validator, error) {
	catalog := lexicon.NewBaseCatalog()
	if err := catalog.LoadEmbedFS(lexicons.FS); err != nil {
		return nil, fmt.Errorf("load embedded lexicons: %w", err)
	}
	return &Validator{
		catalog: catalog,
		flags:   lexicon.LenientMode,
	}, nil
}

func newCollectionTarget(collection string) (cbg.CBORUnmarshaler, error) {
	switch collection {
	case CollectionTicket:
		return new(tangled.TrackTicket), nil
	case CollectionPatch:
		return new(tangled.ReviewPatch), nil
	case CollectionComment:
		return new(tangled.FeedComment), nil
	case CollectionRepoManifest:
		return new(tangled.RepoManifest), nil
	case CollectionRepoDeclaration:
		return new(tangled.RepoDeclaration), nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownCollection, collection)
	}
}

func (v *Validator) validateMap(collection string, data map[string]any) error {
	if data == nil {
		return fmt.Errorf("%w: %s: nil record", ErrInvalidRecord, collection)
	}
	if err := lexicon.ValidateRecord(v.catalog, data, collection, v.flags); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalidRecord, collection, err)
	}
	return nil
}

// ValidateJSON validates a JSON-encoded record against its lexicon schema
// without allocating or returning the typed Go struct.
func (v *Validator) ValidateJSON(collection string, raw []byte) error {
	if _, err := newCollectionTarget(collection); err != nil {
		return err
	}
	data, err := parseJSON(collection, raw)
	if err != nil {
		return err
	}
	data = normalizeLegacyRecord(collection, data)
	return v.validateMap(collection, data)
}

// DecodeRecord validates a record from raw DAG-CBOR bytes (preferred) or a
// decoded JSON map and returns the corresponding generated Tangled struct.
func (v *Validator) DecodeRecord(collection string, recordCBOR []byte, recordMap map[string]any) (any, error) {
	if len(recordCBOR) == 0 {
		if recordMap == nil {
			return nil, fmt.Errorf("%w: %s: empty record payload", ErrInvalidRecord, collection)
		}
		raw, err := json.Marshal(recordMap)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: marshal map: %w", ErrInvalidRecord, collection, err)
		}
		return v.DecodeJSON(collection, raw)
	}
	target, err := newCollectionTarget(collection)
	if err != nil {
		return nil, err
	}
	data, err := atdata.UnmarshalCBOR(recordCBOR)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: parse atdata cbor: %w", ErrInvalidRecord, collection, err)
	}
	if err := v.decodeValidated(collection, data, target); err != nil {
		return nil, err
	}
	return target, nil
}

// DecodeJSON validates a JSON-encoded record against its lexicon schema and
// decodes it into the matching generated Tangled struct.
func (v *Validator) DecodeJSON(collection string, raw []byte) (any, error) {
	target, err := newCollectionTarget(collection)
	if err != nil {
		return nil, err
	}
	data, err := parseJSON(collection, raw)
	if err != nil {
		return nil, err
	}
	if err := v.decodeValidated(collection, data, target); err != nil {
		return nil, err
	}
	return target, nil
}

func parseJSON(collection string, raw []byte) (map[string]any, error) {
	data, err := atdata.UnmarshalJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: parse atdata json: %w", ErrInvalidRecord, collection, err)
	}
	return data, nil
}

// decodeValidated validates data and decodes exactly the validated map into
// target. It round-trips through DAG-CBOR because the generated decoders match
// keys byte-for-byte and skip unknown keys, whereas encoding/json would also
// bind case-insensitive aliases (e.g. "REPO" overriding a validated "repo").
func (v *Validator) decodeValidated(collection string, data map[string]any, target cbg.CBORUnmarshaler) error {
	data = normalizeLegacyRecord(collection, data)
	if err := v.validateMap(collection, data); err != nil {
		return err
	}
	raw, err := atdata.MarshalCBOR(data)
	if err != nil {
		return fmt.Errorf("%w: %s: encode validated cbor: %w", ErrInvalidRecord, collection, err)
	}
	if err := target.UnmarshalCBOR(bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("%w: %s: decode cbor struct: %w", ErrInvalidRecord, collection, err)
	}
	return nil
}

// normalizeLegacyRecord repairs known real-world Tangled record quirks before
// running full lexicon validation and typed decoding.
//
// In the wild, some Tangled clients emit org.tangled.feed.comment with a
// com.atproto.repo.strongRef subject that omits "$type".
func normalizeLegacyRecord(collection string, data map[string]any) map[string]any {
	if collection != CollectionComment || data == nil {
		return data
	}
	sub, ok := data["subject"].(map[string]any)
	if !ok {
		return data
	}
	if _, hasType := sub["$type"]; hasType {
		return data
	}
	if _, hasURI := sub["uri"].(string); !hasURI {
		return data
	}
	if _, hasCID := sub["cid"].(string); !hasCID {
		return data
	}

	cloned := make(map[string]any, len(data))
	for k, val := range data {
		cloned[k] = val
	}
	subCloned := make(map[string]any, len(sub)+1)
	for k, val := range sub {
		subCloned[k] = val
	}
	subCloned["$type"] = "com.atproto.repo.strongRef"
	cloned["subject"] = subCloned
	return cloned
}
