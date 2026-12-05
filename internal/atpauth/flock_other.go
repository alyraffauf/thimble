//go:build !unix

package atpauth

import "context"

const authLockFileName = "auth.lock"

func acquireAuthLock(_ context.Context, _ string) (func(), error) {
	return func() {}, nil
}
