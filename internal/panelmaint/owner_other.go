//go:build !unix

package panelmaint

import "os"

func ownedByProcess(os.FileInfo) bool { return false }
