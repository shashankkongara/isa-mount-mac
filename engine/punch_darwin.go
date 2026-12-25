package main

// #include <fcntl.h>
// #include <errno.h>
//
// static int punch(int fd, off_t off, off_t len) {
//     fpunchhole_t h = {0, 0, off, len};
//     return fcntl(fd, F_PUNCHHOLE, &h) == -1 ? errno : 0;
// }
import "C"

import (
	"os"
	"syscall"
)

// punchHole gives a part of a file back to the disk (APFS). Reading it returns zeros.
func punchHole(f *os.File, off, n int64) error {
	n = (n + 4095) &^ 4095 // whole disk blocks; past the end of the file is fine for the last one
	if e := C.punch(C.int(f.Fd()), C.off_t(off), C.off_t(n)); e != 0 {
		return syscall.Errno(e)
	}
	return nil
}
