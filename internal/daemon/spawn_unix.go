//go:build unix

package daemon

import "syscall"

// detachedAttrs returns process attributes that start a daemon in a new session so it outlives its
// parent and ignores terminal signals sent to the parent's process group.
func detachedAttrs() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
