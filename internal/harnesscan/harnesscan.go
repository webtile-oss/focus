package harnesscan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
)

// MaxFileBytes is the largest configuration file that Scan reads. A larger file is reported as config_too_large.
const MaxFileBytes = 16 << 20

// Product holds the facts about one Webtile product that the scan cannot know.
type Product struct {
	// Name is the display name that messages use, for example "Webtile Example".
	Name string
	// Binary is the command name that the product installs on PATH, for example "webtile-example". The agent skill is the
	// folder of the same name under a skills directory.
	Binary string
	// ServerKey is the key under which the product registers its MCP server in the harness configurations, for example
	// "webtile-example".
	ServerKey string
	// Competing lists name fragments, compared without regard to case, that mark an MCP server, plugin, package or
	// extension of another vendor as one that overlaps with the product, for example "firecrawl" or "brave-search".
	Competing []string
}

// Env supplies the facts about the machine and the caller. DefaultEnv returns the real ones; tests build their own, so
// the scan never depends on the machine it runs on.
type Env struct {
	// Home is the home directory. Without it, no per-user file is read.
	Home string
	// Cwd is the caller's working directory. It resolves a relative CLAUDE_CONFIG_DIR, PI_CODING_AGENT_DIR or CODEX_HOME,
	// and names the project whose project-scope entries are read. Empty skips both.
	Cwd string
	// GOOS selects the platform rules (fallback binary folders, macOS launcher PATH findings).
	GOOS string
	// Getenv reads an environment variable. It supplies PATH and the configuration folder overrides.
	Getenv func(string) string
	// disableSystemFallbacks skips host-global binary directories (/opt/homebrew/bin, /usr/local/bin) in unit tests
	// so synthetic homes do not pick up tools installed on the machine running go test.
	disableSystemFallbacks bool
}

// DefaultEnv returns the Env of the running process.
func DefaultEnv() Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return Env{Home: home, Cwd: cwd, GOOS: runtime.GOOS, Getenv: os.Getenv}
}

// Severity grades a Finding.
type Severity string

// The severities, from a note to a problem that stops the product from working in that tool.
const (
	SeverityInfo  Severity = "info"
	SeverityWarn  Severity = "warn"
	SeverityError Severity = "error"
)

// Finding codes. They are stable: callers and tests match on them.
const (
	// CodeDualInstall: the same tool is installed twice, so the one that a shell runs may not be the one that was set up.
	CodeDualInstall = "dual_install_shadow"
	// CodeBinaryOffPath: the tool is installed, but no folder of PATH holds it.
	CodeBinaryOffPath = "binary_off_path"
	// CodeRelativeConfigDir: a configuration folder variable is a relative path.
	CodeRelativeConfigDir = "relative_config_dir_env"
	// CodeConfigDirIgnoresDefault: a configuration folder variable points away from a folder that holds the product's entry.
	CodeConfigDirIgnoresDefault = "config_dir_env_ignores_default"
	// CodeServerDisabled: the product's server entry is switched off.
	CodeServerDisabled = "server_disabled"
	// CodeCommandMissing: the entry's command is an absolute path that does not exist (ENOENT).
	CodeCommandMissing = "command_missing"
	// CodeCommandNotExecutable: the entry's command exists but cannot be run.
	CodeCommandNotExecutable = "command_not_executable"
	// CodeCommandRelative: the entry's command is a relative path, which depends on the folder the tool starts in.
	CodeCommandRelative = "command_relative"
	// CodeCommandNotFound: the entry's command is a bare name that no folder of PATH holds.
	CodeCommandNotFound = "command_not_found"
	// CodeBareCommandMacOSGUI: the entry's command is a bare name, which an app started from the macOS desktop cannot
	// resolve, because launchd gives it PATH=/usr/bin:/bin.
	CodeBareCommandMacOSGUI = "bare_command_macos_gui"
	// CodeShadowedByPiMCPAdapter: the pi-mcp-adapter package replaces Pi's built-in MCP support; older releases (< 5.0)
	// and PI_MCP_CONFIG_MODE=exclusive ignore mcp.json, while 5.0+ reads mcp.json with codemode/empty behind the mcp proxy.
	CodeShadowedByPiMCPAdapter = "shadowed_by_pi_mcp_adapter"
	// CodeLegacySettingsServers: the entry sits in Claude Code's settings.json, where claude mcp add does not write it.
	CodeLegacySettingsServers = "legacy_settings_mcpservers"
	// CodeDesktopConfigNotLinked: Antigravity's desktop configuration is a separate file from the CLI configuration.
	CodeDesktopConfigNotLinked = "agy_desktop_config_not_linked"
	// CodeNodeNotOnPath: Pi starts through node, which no folder of PATH holds.
	CodeNodeNotOnPath = "node_not_on_path"
	// CodeSkillLocationIgnored: a skill sits in a folder that the tool does not read because a configuration folder
	// variable moves its skills elsewhere.
	CodeSkillLocationIgnored = "skill_location_ignored"
	// CodeCompetingServer, CodeCompetingPlugin: another MCP server, or a plugin, package or extension, overlaps with the
	// product.
	CodeCompetingServer = "competing_server"
	CodeCompetingPlugin = "competing_plugin"
	// CodeConfigUnreadable, CodeConfigInvalid, CodeConfigTooLarge: a configuration file could not be used.
	CodeConfigUnreadable = "config_unreadable"
	CodeConfigInvalid    = "config_invalid"
	CodeConfigTooLarge   = "config_too_large"
)

// Finding is one problem or note about a harness.
type Finding struct {
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	Harness  string   `json:"harness"`
	Message  string   `json:"message"`
	// Path is the file or binary that the finding is about, when there is one.
	Path string `json:"path,omitempty"`
}

// Scope names where a server entry lives.
const (
	// ScopeUser is the user-level configuration that the product's setup manages in the tool.
	ScopeUser = "user"
	// ScopeLocal is Claude Code's per-project entry in .claude.json.
	ScopeLocal = "local"
	// ScopeProject is a file in the caller's project folder.
	ScopeProject = "project"
	// ScopeAdapter is the configuration of the pi-mcp-adapter package.
	ScopeAdapter = "adapter"
	// ScopeDesktop is the separate desktop configuration of Antigravity.
	ScopeDesktop = "desktop"
	// ScopeLegacy is a location that the tool no longer writes.
	ScopeLegacy = "legacy"
)

// Command states of a Server.
const (
	// CommandOK: an absolute path that is an executable file.
	CommandOK = "ok"
	// CommandMissing: an absolute path that does not exist.
	CommandMissing = "missing"
	// CommandNotExecutable: a path that exists and cannot be run.
	CommandNotExecutable = "not_executable"
	// CommandRelative: a path that is relative to the folder the tool starts in.
	CommandRelative = "relative"
	// CommandBareOnPath: a bare name that a folder of PATH holds.
	CommandBareOnPath = "bare_on_path"
	// CommandBareOffPath: a bare name that only a fallback folder holds (see fallbackDirs).
	CommandBareOffPath = "bare_off_path"
	// CommandBareMissing: a bare name that no folder holds.
	CommandBareMissing = "bare_missing"
)

// Server is one entry of the product in a harness configuration.
type Server struct {
	Name   string `json:"name"`
	Scope  string `json:"scope"`
	Source string `json:"source"`
	// Transport is "stdio", "http" or "sse"; empty when the entry does not say.
	Transport string `json:"transport,omitempty"`
	// Command is the executable of a stdio entry, as written. It carries no arguments.
	Command      string `json:"command,omitempty"`
	CommandState string `json:"commandState,omitempty"`
	// Remote is the scheme and host of a URL entry. The path, query and user information are dropped.
	Remote   string `json:"remote,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	// Exposure is Pi's exposure mode of the entry, when it has one.
	Exposure string `json:"exposure,omitempty"`
	// ForwardedEnv lists the names, never the values, of the environment variables that the tool is told to pass to the
	// server (Codex's env_vars). Only a TOML entry has it.
	ForwardedEnv []string `json:"forwardedEnv,omitempty"`
}

// Competitor is a server, plugin, package or extension of another vendor that overlaps with the product.
type Competitor struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
}

// Binary is one installed copy of a tool.
type Binary struct {
	Path string `json:"path"`
	// Resolved is the path with symbolic links followed, when it differs from Path.
	Resolved string `json:"resolved,omitempty"`
	// OnPath reports whether a folder of PATH holds the copy.
	OnPath bool `json:"onPath"`
	// Active marks the copy that a shell resolves the tool name to: the first one on PATH.
	Active bool `json:"active,omitempty"`
}

// Skill is the agent skill of the product in a harness.
type Skill struct {
	Path    string `json:"path"`
	Present bool   `json:"present"`
}

// Harness is what the scan found for one tool.
type Harness struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	// Installed reports whether a copy of the tool exists, on PATH or in a fallback folder.
	Installed bool     `json:"installed"`
	Binaries  []Binary `json:"binaries,omitempty"`
	// ConfigDir is the folder that holds the tool's user configuration, after a folder variable is applied.
	ConfigDir string `json:"configDir,omitempty"`
	// UserFiles lists the files that hold the user-scope entry, whether or not they exist. A finding about one of them
	// means that the user-scope entry could not be read.
	UserFiles []string     `json:"userFiles,omitempty"`
	Servers   []Server     `json:"servers,omitempty"`
	Competing []Competitor `json:"competing,omitempty"`
	// Skills lists the places that the tool reads the product's skill from, and whether the file exists there.
	Skills   []Skill   `json:"skills,omitempty"`
	Findings []Finding `json:"findings,omitempty"`
	// PiMCPAdapterInstalled reports whether pi-mcp-adapter is configured in Pi's settings.json.
	PiMCPAdapterInstalled bool `json:"piMcpAdapterInstalled,omitempty"`
}

// Result is the outcome of one Scan.
type Result struct {
	// Product is the server key that the scan looked for.
	Product   string    `json:"product"`
	OS        string    `json:"os"`
	Harnesses []Harness `json:"harnesses"`
}

// Harness returns the harness with the given name, or nil.
func (r Result) Harness(name string) *Harness {
	for i := range r.Harnesses {
		if r.Harnesses[i].Name == name {
			return &r.Harnesses[i]
		}
	}
	return nil
}

// Findings returns every finding of every harness, in harness order.
func (r Result) Findings() []Finding {
	var all []Finding
	for _, h := range r.Harnesses {
		all = append(all, h.Findings...)
	}
	return all
}

// User returns the product's entry in the user scope, or nil when the tool has none.
func (h *Harness) User() *Server {
	for i := range h.Servers {
		if h.Servers[i].Scope == ScopeUser {
			return &h.Servers[i]
		}
	}
	return nil
}

// OtherScopes returns the scopes other than the user scope that hold an entry of the product, in scan order.
func (h *Harness) OtherScopes() []string {
	var scopes []string
	for _, s := range h.Servers {
		if s.Scope != ScopeUser {
			scopes = append(scopes, s.Scope)
		}
	}
	return scopes
}

// UserFileProblem returns the first finding that says one of the user-scope files could not be used, or nil. A caller
// that is about to change the entry must not guess when this is not nil.
func (h *Harness) UserFileProblem() *Finding {
	for i, f := range h.Findings {
		switch f.Code {
		case CodeConfigUnreadable, CodeConfigInvalid, CodeConfigTooLarge:
			if slices.Contains(h.UserFiles, f.Path) {
				return &h.Findings[i]
			}
		}
	}
	return nil
}

// FindingCodes returns the codes of the harness's findings.
func (h *Harness) FindingCodes() []string {
	codes := make([]string, 0, len(h.Findings))
	for _, f := range h.Findings {
		codes = append(codes, f.Code)
	}
	return codes
}

// HasFinding reports whether the harness has a finding with code.
func (h *Harness) HasFinding(code string) bool {
	for _, f := range h.Findings {
		if f.Code == code {
			return true
		}
	}
	return false
}

// Worst returns the highest severity among the harness's findings, or "" when it has none.
func (h *Harness) Worst() Severity {
	worst := Severity("")
	for _, f := range h.Findings {
		if severityRank(f.Severity) > severityRank(worst) {
			worst = f.Severity
		}
	}
	return worst
}

func severityRank(s Severity) int {
	switch s {
	case SeverityError:
		return 3
	case SeverityWarn:
		return 2
	case SeverityInfo:
		return 1
	default:
		return 0
	}
}

// harnessDefs lists the tools in the order that setup handles them.
var harnessDefs = []struct{ name, label, bin string }{
	{"claude", "Claude Code", "claude"},
	{"agy", "Antigravity", "agy"},
	{"codex", "Codex CLI", "codex"},
	{"grok", "Grok Build", "grok"},
	{"cursor", "Cursor", "cursor"},
	{"pi", "Pi", "pi"},
	{"opencode", "opencode", "opencode"},
}

// scanner carries one scan.
type scanner struct {
	p   Product
	env Env
}

// Scan reads the configuration of every supported tool for product p and returns what it found. It never fails: a file
// that cannot be used becomes a finding of its harness.
func Scan(p Product, env Env) Result {
	if env.Getenv == nil {
		env.Getenv = func(string) string { return "" }
	}
	if env.GOOS == "" {
		env.GOOS = runtime.GOOS
	}
	s := &scanner{p: p, env: env}
	res := Result{Product: p.ServerKey, OS: env.GOOS}
	for _, def := range harnessDefs {
		h := &Harness{Name: def.name, Label: def.label}
		s.findBinaries(h, def.bin)
		switch def.name {
		case "claude":
			s.scanClaude(h)
		case "agy":
			s.scanAgy(h)
		case "codex":
			s.scanCodex(h)
		case "grok":
			s.scanGrok(h)
		case "cursor":
			s.scanCursor(h)
		case "pi":
			s.scanPi(h)
		case "opencode":
			s.scanOpencode(h)
		}
		sortFindings(h.Findings)
		res.Harnesses = append(res.Harnesses, *h)
	}
	return res
}

// sortFindings orders findings by severity (worst first), then by code and path, so the output is stable.
func sortFindings(findings []Finding) {
	sort.SliceStable(findings, func(i, j int) bool {
		a, b := findings[i], findings[j]
		if severityRank(a.Severity) != severityRank(b.Severity) {
			return severityRank(a.Severity) > severityRank(b.Severity)
		}
		if a.Code != b.Code {
			return a.Code < b.Code
		}
		return a.Path < b.Path
	})
}

// add records a finding of h.
func (s *scanner) add(h *Harness, code string, sev Severity, path, msg string) {
	h.Findings = append(h.Findings, Finding{Code: code, Severity: sev, Harness: h.Name, Message: msg, Path: path})
}

// getenv reads a variable, trimmed of surrounding blanks.
func (s *scanner) getenv(name string) string {
	return strings.TrimSpace(s.env.Getenv(name))
}

// configDir returns the folder named by the environment variable name, or def when it is unset. A relative value is
// resolved against the caller's folder and reported, because a tool started from another folder reads another place.
// overridden reports whether the variable decided the folder.
func (s *scanner) configDir(h *Harness, name, def string) (dir string, overridden bool) {
	v := s.getenv(name)
	if v == "" {
		return def, false
	}
	if filepath.IsAbs(v) {
		return filepath.Clean(v), true
	}
	if s.env.Cwd == "" {
		s.add(h, CodeRelativeConfigDir, SeverityWarn, "", name+" is a relative path ("+v+") and the current folder is unknown, so the folder it names cannot be found; set it to an absolute path")
		return def, false
	}
	abs := filepath.Join(s.env.Cwd, v)
	s.add(h, CodeRelativeConfigDir, SeverityWarn, abs, name+" is a relative path ("+v+"); it resolves to "+abs+" from the current folder, and a tool started from another folder reads a different one. Set it to an absolute path")
	return abs, true
}

// home joins elem to the home directory, or returns "" when the home directory is unknown.
func (s *scanner) home(elem ...string) string {
	if s.env.Home == "" {
		return ""
	}
	return filepath.Join(append([]string{s.env.Home}, elem...)...)
}

// skillPath is where a skills folder holds the product's skill.
func (s *scanner) skillPath(skillsDir string) string {
	return filepath.Join(skillsDir, s.p.Binary, "SKILL.md")
}

// addSkill records whether the skill file exists at path.
func (s *scanner) addSkill(h *Harness, path string) {
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	h.Skills = append(h.Skills, Skill{Path: path, Present: err == nil && info.Mode().IsRegular()})
}

// jsonString returns the string held by raw, or "" when raw is not a string.
func jsonString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// jsonBool returns the boolean held by raw and whether raw held one.
func jsonBool(raw json.RawMessage) (value, ok bool) {
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return false, false
	}
	return value, true
}

// matchesCompeting reports whether name contains one of the product's competing fragments.
func (s *scanner) matchesCompeting(name string) bool {
	lower := strings.ToLower(name)
	if lower == "" || lower == strings.ToLower(s.p.ServerKey) {
		return false
	}
	for _, frag := range s.p.Competing {
		if frag != "" && strings.Contains(lower, strings.ToLower(frag)) {
			return true
		}
	}
	return false
}

// addCompeting records a competing server, plugin, package or extension, once per name and kind.
func (s *scanner) addCompeting(h *Harness, name, kind, source string) {
	if !s.matchesCompeting(name) {
		return
	}
	for _, c := range h.Competing {
		if c.Name == name && c.Kind == kind {
			return
		}
	}
	h.Competing = append(h.Competing, Competitor{Name: name, Kind: kind, Source: source})
	code := CodeCompetingPlugin
	if kind == "server" {
		code = CodeCompetingServer
	}
	s.add(h, code, SeverityInfo, source, name+" ("+kind+") overlaps with "+s.productName()+"; an agent may pick either")
}

// productName returns the display name, or the binary name when none is set.
func (s *scanner) productName() string {
	if s.p.Name != "" {
		return s.p.Name
	}
	return s.p.Binary
}
