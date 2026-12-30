//go:build !(linux && amd64)

package files

import "os"

// triggerAsyncWriteback is a no-op on non-linux/amd64 platforms.
func triggerAsyncWriteback(_ *os.File, _, _ int64) {}
