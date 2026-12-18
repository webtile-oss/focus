//go:build windows

package diskpath

import (
	"fmt"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// maxProcessDirUnits is the longest working directory, in UTF-16 code units, that Windows can start a process in.
const maxProcessDirUnits = 247

// extendedPrefix makes GetShortPathName accept a path longer than MAX_PATH.
const extendedPrefix = `\\?\`

func processDir(dir string) (string, error) {
	units := utf16Units(dir)
	if units <= maxProcessDirUnits {
		return dir, nil
	}
	if short, err := shortPath(dir); err == nil && utf16Units(short) <= maxProcessDirUnits {
		return short, nil
	}
	return "", fmt.Errorf("the path is %d characters and Windows cannot start a program in a folder longer than %d characters; move the workspace to a shorter path (for example with subst)", units, maxProcessDirUnits)
}

// shortPath returns the 8.3 short form of dir, without the extended-length prefix.
func shortPath(dir string) (string, error) {
	long, err := windows.UTF16PtrFromString(extendedPrefix + dir)
	if err != nil {
		return "", err
	}
	size, err := windows.GetShortPathName(long, nil, 0)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, size)
	n, err := windows.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(windows.UTF16ToString(buf[:n]), extendedPrefix), nil
}

func utf16Units(s string) int {
	return len(utf16.Encode([]rune(s)))
}
