//go:build !unix

package storage

import "io/fs"

// blobFileIdentity has no portable file identity here; size and
// modification time name the file.
func blobFileIdentity(fs.FileInfo) string { return "" }
