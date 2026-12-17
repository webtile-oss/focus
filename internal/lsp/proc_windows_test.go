//go:build windows

package lsp

import (
	"os/exec"
	"testing"
	"time"
)

func TestWindowsJobObjectTerminatesChildTree(t *testing.T) {
	// Start cmd.exe spawning a child timeout/ping wait so Job Object teardown exercises multi-process cleanup.
	cmd := exec.CommandContext(t.Context(), "cmd.exe", "/c", "ping -n 30 127.0.0.1 >nul")
	configureChildProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	attachChildProcess(cmd)

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	// Give cmd.exe a brief moment to spawn ping.exe inside the job.
	time.Sleep(150 * time.Millisecond)

	if err := killProcessGroup(cmd); err != nil {
		t.Fatalf("killProcessGroup: %v", err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("process tree did not exit after killProcessGroup")
	}
	releaseChildProcess(cmd)
}
