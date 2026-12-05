//go:build unix

package tsv

import (
	"os"
	"syscall"
)

// The search region of an hour file is shared between the live writer
// (tsvd) and late writers (tsvctl annotate, offline detectors). Both take
// an exclusive flock on the file around every read-modify-write of the
// summary, chunk directory and event table, and re-read what the other
// side may have changed before writing. Frame records are append-only and
// written by the live writer alone, so they need no lock.

func lockFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			return err
		}
	}
}

func unlockFile(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
