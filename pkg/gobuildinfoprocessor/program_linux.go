package gobuildinfoprocessor

import (
	"os"
	"syscall"
)

// programID tells program files apart. Their name, size and time do not: image builds often set a
// fixed time, and two versions of a program can have the same size.
type programID struct {
	device, inode uint64
	// changed tells a new file from a deleted one whose inode number it got.
	changed syscall.Timespec
}

func identifyProgram(executable *os.File) (programID, bool) {
	info, err := executable.Stat()
	if err != nil {
		return programID{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return programID{}, false
	}
	return programID{device: uint64(stat.Dev), inode: stat.Ino, changed: stat.Ctim}, true
}
