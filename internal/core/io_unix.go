//go:build !windows

package core

import "os"

func replaceFile(source, dest string) error { return os.Rename(source, dest) }

func replaceFileFast(source, dest string) error { return os.Rename(source, dest) }
