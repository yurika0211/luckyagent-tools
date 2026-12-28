//go:build !linux

package sandbox

import "os"

func multipleLinks(os.FileInfo) bool { return false }
