//go:build !linux

package agent

import "os"

func dropFileCache(*os.File) {}
