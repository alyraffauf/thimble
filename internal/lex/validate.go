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
	_, err := v.validateAndNormalizeJSON(collection, raw)
	return err
}

// DecodeRecord validates a record from raw DAG-CBOR bytes (preferred) or a
// decoded JSON map and returns the corresponding generated Tangled struct.
func (v *Validator) DecodeRecord(collection string, recordCBOR []byte, recordMap map[string]any) (any, error) {
	target, err := newCollectionTarget(collection)
	if err != nil {
		return nil, err
	}
	if len(recordCBOR) > 0 {
		if err := v.decodeCBOR(collection, recordCBOR, target); err != nil {
			return nil, err
		}
		return target, nil
	}
	if recordMap == nil {
		return nil, fmt.Errorf("%w: %s: empty record payload", ErrInvalidRecord, collection)
	}
	raw, err := json.Marshal(recordMap)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: marshal map: %w", ErrInvalidRecord, collection, err)
	}
	if err := v.decodeJSONInto(collection, raw, target); err != nil {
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
	if err := v.decodeJSONInto(collection, raw, target); err != nil {
		return nil, err
	}
	return target, nil
}

func (v *Validator) validateAndNormalizeJSON(collection string, raw []byte) ([]byte, error) {
	data, err := atdata.UnmarshalJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: parse atdata json: %w", ErrInvalidRecord, collection, err)
	}
	if normalized, changed := normalizeLegacyRecord(collection, data); changed {
		data = normalized
		raw, err = json.Marshal(data)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: marshal normalized json: %w", ErrInvalidRecord, collection, err)
		}
	}
	if err := v.validateMap(collection, data); err != nil {
		return nil, err
	}
	return raw, nil
}

func (v *Validator) decodeJSONInto(collection string, raw []byte, target any) error {
	normalizedRaw, err := v.validateAndNormalizeJSON(collection, raw)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(normalizedRaw, target); err != nil {
		return fmt.Errorf("%w: %s: decode struct: %w", ErrInvalidRecord, collection, err)
	}
	return nil
}

func (v *Validator) decodeCBOR(collection string, recordCBOR []byte, target cbg.CBORUnmarshaler) error {
	data, err := atdata.UnmarshalCBOR(recordCBOR)
	if err != nil {
		return fmt.Errorf("%w: %s: parse atdata cbor: %w", ErrInvalidRecord, collection, err)
	}
	normalized, changed := normalizeLegacyRecord(collection, data)
	if err := v.validateMap(collection, normalized); err != nil {
		return err
	}
	if !changed {
		if err := target.UnmarshalCBOR(bytes.NewReader(recordCBOR)); err != nil {
			return fmt.Errorf("%w: %s: decode cbor struct: %w", ErrInvalidRecord, collection, err)
		}
		return nil
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return fmt.Errorf("%w: %s: marshal normalized cbor: %w", ErrInvalidRecord, collection, err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("%w: %s: decode normalized struct: %w", ErrInvalidRecord, collection, err)
	}
	return nil
}

// normalizeLegacyRecord repairs known real-world Tangled record quirks before
// running full lexicon validation and typed decoding.
//
// In the wild, some Tangled clients emit org.tangled.feed.comment with a
// com.atproto.repo.strongRef subject that omits "$type".
func normalizeLegacyRecord(collection string, data map[string]any) (map[string]any, bool) {
	if collection != CollectionComment || data == nil {
		return data, false
	}
	sub, ok := data["subject"].(map[string]any)
	if !ok {
		return data, false
	}
	if _, hasType := sub["$type"]; hasType {
		return data, false
	}
	if _, hasURI := sub["uri"].(string); !hasURI {
		return data, false
	}
	if _, hasCID := sub["cid"].(string); !hasCID {
		return data, false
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
	return cloned, true
}
