package main

import (
	"os"
	"syscall"
)

// punchHole gives a part of a file back to the disk. Reading it returns zeros.
func punchHole(f *os.File, off, n int64) error {
	const keepSize, punch = 1, 2
	return syscall.Fallocate(int(f.Fd()), keepSize|punch, off, n)
}
