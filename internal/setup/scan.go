package setup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/harnesscan"
)

// setupCompeting lists name fragments of other vendors' LSP and code-intelligence tools. A server,
// plugin, or extension whose name contains one of them is reported as overlapping with webtile-focus.
var setupCompeting = []string{
	"gopls-lsp", "rust-analyzer-lsp", "typescript-lsp", "pyright-lsp", "clangd-lsp",
	"pi-lens", "gitnexus", "serena", "cclsp", "lsp-mcp",
}

// setupProduct returns the product metadata that the read-only harness scan requires.
func setupProduct() harnesscan.Product {
	return harnesscan.Product{
		Name:      brand.ProductFocus.Title,
		Binary:    brand.BinaryName,
		ServerKey: brand.MCPServerName(),
		Competing: setupCompeting,
	}
}

// goos returns the operating system of the host that env describes.
func (e Env) goos() string {
	if e.GOOS == "" {
		return runtime.GOOS
	}
	return e.GOOS
}

// scanEnv returns the environment that the harness scan reads, from the same host facts as setup.
func (e Env) scanEnv() harnesscan.Env {
	getenv := e.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	return harnesscan.Env{Home: e.Home, Cwd: e.Cwd, GOOS: e.goos(), Getenv: getenv}
}

// Scan reads the configuration of the agent tools, with no subprocess and no write.
func Scan(env Env) harnesscan.Result {
	return harnesscan.Scan(setupProduct(), env.scanEnv())
}

// setupConfigDirVars are the variables that move an agent tool's configuration folder. A relative value
// names a different place for every working directory, so setup resolves it against the caller's folder
// before it reaches a tool.
var setupConfigDirVars = []string{"CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "CODEX_HOME"}

// darwinToolDirs are the folders that Homebrew and per-user installers use on macOS. A tool started
// from the desktop has PATH=/usr/bin:/bin, so setup appends them after the caller's PATH for the
// commands it runs.
func darwinToolDirs(home string) []string {
	dirs := []string{"/opt/homebrew/bin", "/usr/local/bin"}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	return dirs
}

// childEnv returns the environment of the agent tool commands that setup runs. It drops every
// WEBTILE_* variable, resolves relative configuration folder variables against the caller's folder
// so that a tool run in an isolated folder writes to the folder that setup reads, and on macOS
// appends the usual tool folders to PATH.
func (e Env) childEnv() []string {
	environ := os.Environ
	if e.Environ != nil {
		environ = e.Environ
	}
	return setupChildEnv(environ(), e.Cwd, e.Home, e.goos())
}

func setupChildEnv(environ []string, cwd, home, goos string) []string {
	scrub := strings.ToUpper(brand.ScrubEnvPrefix())
	out := make([]string, 0, len(environ)+1)
	pathSeen := false
	for _, kv := range environ {
		key, value, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			out = append(out, kv)
			continue
		}
		switch {
		case strings.HasPrefix(strings.ToUpper(key), scrub):
			continue
		case isConfigDirVar(key) && value != "" && !filepath.IsAbs(value) && cwd != "":
			kv = key + "=" + filepath.Join(cwd, value)
		case goos == "darwin" && strings.EqualFold(key, "PATH"):
			pathSeen = true
			kv = key + "=" + appendMissingDirs(value, darwinToolDirs(home))
		}
		out = append(out, kv)
	}
	if goos == "darwin" && !pathSeen {
		out = append(out, "PATH="+appendMissingDirs("/usr/bin:/bin", darwinToolDirs(home)))
	}
	return out
}

func isConfigDirVar(key string) bool {
	return slices.ContainsFunc(setupConfigDirVars, func(name string) bool { return strings.EqualFold(key, name) })
}

// appendMissingDirs appends the folders of dirs that the colon-separated list lacks.
func appendMissingDirs(list string, dirs []string) string {
	have := map[string]bool{}
	for d := range strings.SplitSeq(list, ":") {
		have[d] = true
	}
	for _, d := range dirs {
		if !have[d] {
			list += ":" + d
		}
	}
	return list
}

// toolBinary returns the copy of the tool that setup runs: the one a shell finds first, or else the first one found.
func toolBinary(h *harnesscan.Harness) string {
	for _, b := range h.Binaries {
		if b.Active {
			return b.Path
		}
	}
	if len(h.Binaries) > 0 {
		return h.Binaries[0].Path
	}
	return ""
}

// plannedScopes returns the scopes other than the user scope in which the tool holds a webtile-focus
// entry and that setup names in a note. Legacy, adapter, and desktop locations have findings of their own.
func plannedScopes(h *harnesscan.Harness) []string {
	var scopes []string
	for _, s := range h.OtherScopes() {
		if (s == harnesscan.ScopeLocal || s == harnesscan.ScopeProject) && !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	return scopes
}

// planNotes returns the findings of h that the user should read next to the plan: warnings and errors.
func planNotes(h *harnesscan.Harness) []string {
	var notes []string
	for _, f := range h.Findings {
		if f.Severity == harnesscan.SeverityInfo {
			continue
		}
		notes = append(notes, f.Message)
	}
	return notes
}

// brokenEntryReason says why the registered entry cannot start the server, or "" when it can, or when
// the user switched it off on purpose, which setup never undoes.
func brokenEntryReason(user *harnesscan.Server, goos string) string {
	if user == nil || user.Disabled {
		return ""
	}
	switch user.CommandState {
	case harnesscan.CommandMissing:
		return "its command " + user.Command + " does not exist"
	case harnesscan.CommandNotExecutable:
		return "its command " + user.Command + " cannot be run"
	case harnesscan.CommandBareMissing, harnesscan.CommandBareOffPath:
		return "its command " + user.Command + " is not on PATH"
	case harnesscan.CommandBareOnPath:
		if goos == "darwin" {
			return "its command " + user.Command + " is a bare name, which a tool started from the macOS desktop cannot resolve"
		}
	}
	return ""
}

// codexForwardedEnv lists the variables that Codex passes on to an MCP server when the entry lists
// them. Without env_vars, Codex starts MCP servers with a scrubbed environment, causing the server
// and hooks/CLI to use different runtime, cache, configuration, and data directories.
var codexForwardedEnv = []string{"XDG_RUNTIME_DIR", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"}

// missingForwardedEnv returns the names of codexForwardedEnv that the entry does not list.
func missingForwardedEnv(user *harnesscan.Server) []string {
	if user == nil {
		return nil
	}
	var missing []string
	for _, name := range codexForwardedEnv {
		if !slices.Contains(user.ForwardedEnv, name) {
			missing = append(missing, name)
		}
	}
	return missing
}

// tomlHeaderLine matches a table or array-of-tables header line.
var tomlHeaderLine = regexp.MustCompile(`^\s*\[\[?[^\[\]]+\]\]?\s*(#.*)?$`)

// tomlEnvVarsLine matches the line that sets env_vars.
var tomlEnvVarsLine = regexp.MustCompile(`^\s*env_vars\s*=`)

// withCodexEnvVars returns text with env_vars set to names in the [mcp_servers.<key>] table, changing
// nothing else: the file is the user's, so it is edited line by line and never re-encoded. It reports
// false when the table is not found or its env_vars value spans several lines.
func withCodexEnvVars(text, key string, names []string) (string, bool) {
	lines := strings.Split(text, "\n")
	headers := map[string]bool{
		"[mcp_servers." + key + "]":         true,
		"[mcp_servers.\"" + key + "\"]":     true,
		"[mcp_servers.'" + key + "']":       true,
		"[ mcp_servers . " + key + " ]":     true,
		"[ mcp_servers . \"" + key + "\" ]": true,
	}
	start := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if before, _, found := strings.Cut(trimmed, "#"); found {
			trimmed = strings.TrimSpace(before)
		}
		if headers[trimmed] {
			start = i
			break
		}
	}
	if start < 0 {
		return text, false
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if tomlHeaderLine.MatchString(lines[i]) {
			end = i
			break
		}
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = `"` + n + `"`
	}
	line := "env_vars = [" + strings.Join(quoted, ", ") + "]"
	insertAt := start + 1
	for i := start + 1; i < end; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if tomlEnvVarsLine.MatchString(lines[i]) {
			value, _, _ := strings.Cut(lines[i], "#")
			if !strings.HasSuffix(strings.TrimSpace(value), "]") {
				return text, false
			}
			lines[i] = line
			return strings.Join(lines, "\n"), true
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			insertAt = i + 1
		}
	}
	lines = slices.Insert(lines, insertAt, line)
	return strings.Join(lines, "\n"), true
}

// editCodexEnvVars sets env_vars on the product's entry in the Codex configuration file at path.
// When the file is a symbolic link, the target file is edited and the link stays in place. The edit
// goes through a temporary file next to the target, preserves its mode, and restores the previous
// content when the result no longer scans as a valid configuration.
func editCodexEnvVars(path string, names []string, scanEnv harnesscan.Env) error {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", target)
	}
	original, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	edited, ok := withCodexEnvVars(string(original), setupServerName, names)
	if !ok {
		return fmt.Errorf("could not find a one-line env_vars setting or the [mcp_servers.%s] table in %s; add env_vars = [%s] to that table by hand", setupServerName, path, strings.Join(names, ", "))
	}
	if edited == string(original) {
		return nil
	}
	if err := replaceFileAtomically(target, []byte(edited), info.Mode().Perm()); err != nil {
		return err
	}
	res := harnesscan.Scan(setupProduct(), scanEnv)
	if h := res.Harness("codex"); h == nil || h.UserFileProblem() != nil {
		if rerr := replaceFileAtomically(target, original, info.Mode().Perm()); rerr != nil {
			return errors.Join(errors.New("the edited Codex configuration could not be read back"), rerr)
		}
		return errors.New("the edited Codex configuration could not be read back, so setup restored the previous file")
	}
	return nil
}

// replaceFileAtomically writes data to path through a temporary file in the same folder. A symbolic
// link at path is resolved first so the temporary file is created next to the target and the link
// stays in place.
func replaceFileAtomically(path string, data []byte, mode fs.FileMode) error {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(name, target)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}
