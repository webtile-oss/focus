//go:build !unix

package daemon

import "syscall"

// detachedProcess is the Windows DETACHED_PROCESS creation flag (no console window).
const detachedProcess uint32 = 0x00000008

// detachedAttrs returns process attributes that start a daemon detached from its parent console
// and in its own process group.
func detachedAttrs() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP}
}
