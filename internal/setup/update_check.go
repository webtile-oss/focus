package setup

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/selfupdate"
)

// setupUpdateCheckQuestion is asked once on the controlling terminal when update-check is unset.
const setupUpdateCheckQuestion = "Check GitHub once a day for new " + brand.BinaryName + " releases? Your agent tells you when one is out."

// updateCheckNoTerminalLine is printed when setup cannot open a terminal to ask about release checks.
const updateCheckNoTerminalLine = "update check: off, not asked: no terminal to answer on. Turn it on with: " + brand.BinaryName + " setup --update-check=on"

// updateCheckRequest holds the setup flags affecting the daily update check setting.
type updateCheckRequest struct {
	value string
	yes   bool
	undo  bool
	dry   bool
}

// updateCheckAction describes the remaining update-check work after planning.
type updateCheckAction int

const (
	// updateCheckUnknown is the zero value sentinel for an uninitialized update-check plan.
	updateCheckUnknown updateCheckAction = iota
	// updateCheckDone means the status, dry-run plan, explicit write, or error was already handled.
	updateCheckDone
	// updateCheckAsk means setup should ask once on the controlling terminal.
	updateCheckAsk
	// updateCheckRemove means --undo found an existing setting file to delete after confirmation.
	updateCheckRemove
)

// updateCheckPlan is the planned update-check work for one setup invocation.
type updateCheckPlan struct {
	action   updateCheckAction
	path     string
	envValue string
	written  bool
	failed   bool
}

// planUpdateCheck resolves what setup will do for the daily release check and writes its status
// line to stdout. It never opens a terminal, and on --undo it defers file deletion until confirmed.
func planUpdateCheck(env Env, req updateCheckRequest, stdout io.Writer) updateCheckPlan {
	configDir, err := env.userConfigDir()
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, the user config directory is unknown: %v\n", err)
		return updateCheckPlan{action: updateCheckDone, failed: true}
	}
	path := selfupdate.SettingPathIn(configDir)
	envValue := env.getenv(selfupdate.EnvVar)

	if req.undo {
		if req.dry {
			_, _ = fmt.Fprintf(stdout, "update check: would remove the setting %s\n", path)
			return updateCheckPlan{action: updateCheckDone}
		}
		if path == "" {
			_, _ = fmt.Fprintln(stdout, "update check: not set, nothing to remove")
			return updateCheckPlan{action: updateCheckDone}
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			_, _ = fmt.Fprintln(stdout, "update check: not set, nothing to remove")
			return updateCheckPlan{action: updateCheckDone}
		}
		if err != nil {
			_, _ = fmt.Fprintf(stdout, "update check: not changed, check update check setting %s: %v\n", path, err)
			return updateCheckPlan{action: updateCheckDone, failed: true}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			_, _ = fmt.Fprintf(stdout, "update check: not changed, refusing symlink %s\n", path)
			return updateCheckPlan{action: updateCheckDone, failed: true}
		}
		_, _ = fmt.Fprintf(stdout, "update check: remove setting %s\n", path)
		return updateCheckPlan{action: updateCheckRemove, path: path}
	}

	if req.value != "" {
		failed := writeUpdateCheck(path, req.value == "on", envValue, req.dry, stdout)
		return updateCheckPlan{
			action:  updateCheckDone,
			written: !req.dry && !failed,
			failed:  failed,
		}
	}

	state, err := selfupdate.Resolve(envValue, path)
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return updateCheckPlan{action: updateCheckDone, failed: true}
	}
	switch state.Source {
	case selfupdate.EnvVar:
		_, _ = fmt.Fprintf(stdout, "update check: %s, %s, so the setting file is not asked about. Unset %s to use the setting file.\n",
			updateCheckStateWord(state.On), state.DescribeSource(), selfupdate.EnvVar)
		return updateCheckPlan{action: updateCheckDone}
	case selfupdate.SourceFile:
		if state.On {
			_, _ = fmt.Fprintf(stdout, "update check: on, %s. Turn it off with: %s setup --update-check=off\n", state.DescribeSource(), brand.BinaryName)
			return updateCheckPlan{action: updateCheckDone}
		}
		_, _ = fmt.Fprintf(stdout, "update check: off, %s. Turn it on with: %s setup --update-check=on\n", state.DescribeSource(), brand.BinaryName)
		return updateCheckPlan{action: updateCheckDone}
	}

	// --yes answers prompts about agent harnesses only; it never turns the daily release check on.
	if req.yes {
		_, _ = fmt.Fprintf(stdout, "update check: off (not set); --yes never turns the daily release check on. Turn it on with: %s setup --update-check=on\n", brand.BinaryName)
		return updateCheckPlan{action: updateCheckDone}
	}
	if req.dry {
		_, _ = fmt.Fprintln(stdout, "update check: off; a real interactive run asks [y/N], or pass --update-check=on")
		return updateCheckPlan{action: updateCheckDone}
	}
	return updateCheckPlan{action: updateCheckAsk, path: path, envValue: envValue}
}

// askAndWriteUpdateCheck asks the daily release check question on r and saves the answer.
// The default answer is no so pressing Enter keeps the release check off.
func askAndWriteUpdateCheck(p updateCheckPlan, r *bufio.Reader, stdout, stderr io.Writer) (failed bool) {
	return writeUpdateCheck(p.path, askYesNoDefaultNo(stderr, r, setupUpdateCheckQuestion), p.envValue, false, stdout)
}

func updateCheckStateWord(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// writeUpdateCheck saves on to path, or reports what a dry run would save.
func writeUpdateCheck(path string, on bool, envValue string, dry bool, stdout io.Writer) (failed bool) {
	want := updateCheckStateWord(on)
	if dry {
		_, _ = fmt.Fprintf(stdout, "update check: would be set to %s in %s\n", want, path)
		return false
	}
	if path == "" {
		_, _ = fmt.Fprintln(stdout, "update check: not changed, the update check setting path is empty")
		return true
	}
	if err := selfupdate.Write(path, on); err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return true
	}
	line := fmt.Sprintf("update check: %s, saved in %s", want, path)
	if envValue != "" {
		line += fmt.Sprintf("; %s=%s still decides when %s runs", selfupdate.EnvVar, envValue, brand.BinaryName)
	}
	_, _ = fmt.Fprintln(stdout, line)
	return false
}

// removeUpdateCheck deletes the update-check setting file at path.
func removeUpdateCheck(path string, stdout io.Writer) (failed bool) {
	removed, err := selfupdate.Remove(path)
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return true
	}
	if !removed {
		_, _ = fmt.Fprintln(stdout, "update check: not set, nothing to remove")
		return false
	}
	_, _ = fmt.Fprintf(stdout, "update check: setting removed from %s\n", path)
	return false
}
