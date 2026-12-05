package atpauth

import (
	"crypto/sha256"
	"encoding/hex"
)

// hashedName returns a filesystem-safe name for an identifier such as a DID, so
// state paths never embed raw identifiers.
func hashedName(identifier string) string {
	digest := sha256.Sum256([]byte(identifier))
	return hex.EncodeToString(digest[:])
}
