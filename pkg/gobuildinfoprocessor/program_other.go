//go:build !linux

package gobuildinfoprocessor

import "os"

type programID struct{}

// identifyProgram finds nothing: the profiler runs on Linux only.
func identifyProgram(*os.File) (programID, bool) {
	return programID{}, false
}
