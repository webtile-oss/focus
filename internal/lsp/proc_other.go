//go:build !unix && !windows

package lsp

import "os/exec"

func configureChildProcess(_ *exec.Cmd) {}

func attachChildProcess(_ *exec.Cmd) {}

func releaseChildProcess(_ *exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
