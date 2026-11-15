//go:build !linux

package node

import "os"

func dropFileCache(*os.File) {}
