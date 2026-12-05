//go:build !unix

package codexauth

import "context"

const codexLockFileName = "codex.lock"

func acquireCodexLock(_ context.Context, _ string) (func(), error) {
	return func() {}, nil
}
