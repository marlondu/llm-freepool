//go:build unix

package store

import (
	"os"
	"syscall"
)

// dirOwner reports the uid/gid that owns fi.
//
// It is used so that a state file always ends up owned by whoever owns the
// state directory, no matter which uid wrote it. See Save for why that matters.
func dirOwner(fi os.FileInfo) (uid, gid int, ok bool) {
	st, isStat := fi.Sys().(*syscall.Stat_t)
	if !isStat {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}
