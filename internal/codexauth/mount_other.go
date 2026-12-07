//go:build unix && !linux

package codexauth

// verifySameMountID is a no-op where mount IDs are unavailable; the st_dev
// comparison in verifySameMount still applies.
func verifySameMountID(_, _ string) error { return nil }
