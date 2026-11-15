package agent

import (
	"os"

	"golang.org/x/sys/unix"
)

// dropFileCache asks Linux to drop the file's clean cached pages. It needs no
// privilege and leaves the file and any dirty or mapped pages untouched.
func dropFileCache(file *os.File) {
	_ = unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED)
}
