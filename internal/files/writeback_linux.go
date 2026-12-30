//go:build linux && amd64

package files

import (
	"os"
	"syscall"
)

const syncFileRangeWrite = 2 // SYNC_FILE_RANGE_WRITE

// triggerAsyncWriteback initiates non-blocking Linux page-cache writeback for
// [off, off+nbytes) on f so dirty pages drain smoothly without stalling PutFile.
func triggerAsyncWriteback(f *os.File, off, nbytes int64) {
	if f == nil || nbytes <= 0 {
		return
	}
	_, _, _ = syscall.Syscall6(
		syscall.SYS_SYNC_FILE_RANGE,
		f.Fd(),
		uintptr(off),
		uintptr(nbytes),
		syncFileRangeWrite,
		0,
		0,
	)
}
