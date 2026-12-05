//go:build !unix

package daemon

import "context"

func acquirePRFileLock(_ context.Context, _, _ string) (func(), error) {
	return func() {}, nil
}
