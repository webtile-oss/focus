//go:build windows

package lsp

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	childJobsMu sync.Mutex
	childJobs   = make(map[*exec.Cmd]windows.Handle)
)

func configureChildProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

// attachChildProcess assigns cmd and any already-spawned descendants (for example node.exe launched
// under a .cmd wrapper) to a Win32 Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
// Closing the job handle on shutdown or unexpected daemon exit terminates the entire process tree.
func attachChildProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), //nolint:gosec // G103: Win32 SetInformationJobObject expects a pointer to JOBOBJECT_EXTENDED_LIMIT_INFORMATION.
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	rootPID := uint32(cmd.Process.Pid) //nolint:gosec // G115: Windows PIDs fit in uint32.
	assigned := assignLSPProcessTree(job, rootPID)
	// Second pass catches descendants spawned between cmd.Start and the first snapshot.
	if assignLSPProcessTree(job, rootPID) {
		assigned = true
	}
	if !assigned {
		_ = windows.CloseHandle(job)
		return
	}
	childJobsMu.Lock()
	if prev, ok := childJobs[cmd]; ok {
		_ = windows.CloseHandle(prev)
	}
	childJobs[cmd] = job
	childJobsMu.Unlock()
}

// releaseChildProcess terminates any surviving descendants inside cmd's Win32 Job Object and closes
// the job handle. It is safe to call multiple times.
func releaseChildProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	childJobsMu.Lock()
	job, ok := childJobs[cmd]
	delete(childJobs, cmd)
	childJobsMu.Unlock()
	if !ok {
		return
	}
	_ = windows.TerminateJobObject(job, 1)
	_ = windows.CloseHandle(job)
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil {
		return nil
	}
	childJobsMu.Lock()
	job, hasJob := childJobs[cmd]
	delete(childJobs, cmd)
	childJobsMu.Unlock()
	if hasJob {
		err := windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		if err == nil {
			return nil
		}
	}
	if cmd.Process == nil {
		return nil
	}
	if cmd.Process.Pid > 0 {
		terminateLSPProcessTree(uint32(cmd.Process.Pid)) //nolint:gosec // G115: Windows PIDs fit in uint32.
	}
	return cmd.Process.Kill()
}

func assignLSPProcessTree(job windows.Handle, rootPID uint32) bool {
	assigned := false
	for _, pid := range collectLSPProcessTree(rootPID) {
		h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
		if err != nil {
			continue
		}
		if err := windows.AssignProcessToJobObject(job, h); err == nil {
			assigned = true
		}
		_ = windows.CloseHandle(h)
	}
	return assigned
}

func terminateLSPProcessTree(rootPID uint32) {
	for _, pid := range collectLSPProcessTree(rootPID) {
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
		if err != nil {
			continue
		}
		_ = windows.TerminateProcess(h, 1)
		_ = windows.CloseHandle(h)
	}
}

func collectLSPProcessTree(rootPID uint32) []uint32 {
	out := []uint32{rootPID}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	children := make(map[uint32][]uint32)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return out
	}
	for {
		if pe.ProcessID != 0 && pe.ParentProcessID != pe.ProcessID {
			children[pe.ParentProcessID] = append(children[pe.ParentProcessID], pe.ProcessID)
		}
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}

	seen := map[uint32]bool{rootPID: true}
	for i := 0; i < len(out); i++ {
		for _, child := range children[out[i]] {
			if !seen[child] {
				seen[child] = true
				out = append(out, child)
			}
		}
	}
	return out
}
