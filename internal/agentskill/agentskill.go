// Package agentskill holds the agent skill (SKILL.md) that "webtile-focus setup" installs for coding agents,
// so an agent knows Webtile Focus is the local LSP code-intelligence MCP server and CLI on the machine.
package agentskill

import (
	"bytes"
	_ "embed"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
)

// Name is the skill name and folder name in a skills directory.
const Name = brand.BinaryName

// FileName is the exact skill filename agents discover.
const FileName = "SKILL.md"

// markerPrefix identifies a SKILL.md managed by webtile-focus setup.
const markerPrefix = "<!-- webtile-focus:managed "

const title = "# Webtile Focus\n\n"

//go:embed webtile-focus/SKILL.md
var source string

// Render returns the SKILL.md for a machine where command invokes webtile-focus.
func Render(command string) []byte {
	if command == "" || command == brand.BinaryName {
		return []byte(source)
	}
	quoted := "`" + command + "`"
	if strings.Contains(command, "`") {
		quoted = `"` + command + `"`
	}
	note := "On this machine, run it as " + quoted + ": `" + brand.BinaryName + "` is not on PATH as this command. " +
		"Use that path wherever this file says `" + brand.BinaryName + "`.\n\n"
	i := strings.Index(source, title)
	if i < 0 {
		return []byte(source)
	}
	cut := i + len(title)
	return []byte(source[:cut] + note + source[cut:])
}

const markerWindow = 4096

// Managed reports whether data carries the setup-managed marker line near the top of the file.
func Managed(data []byte) bool {
	if len(data) > markerWindow {
		data = data[:markerWindow]
	}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte(markerPrefix)) {
			return true
		}
	}
	return false
}
