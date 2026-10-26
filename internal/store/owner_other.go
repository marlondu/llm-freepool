//go:build !unix

package store

import "os"

// dirOwner cannot determine ownership on this platform, so Save leaves the file
// owned by the writing process. Deployments that need the ownership guarantee
// run on Linux (see owner_unix.go).
func dirOwner(fi os.FileInfo) (uid, gid int, ok bool) {
	return 0, 0, false
}
