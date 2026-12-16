package harnesscan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The files that the scan opens, and nothing else:
//
//	claude   <home>/.claude.json or $CLAUDE_CONFIG_DIR/.claude.json, <config>/settings.json, settings.local.json,
//	         <config>/plugins/installed_plugins.json, <cwd>/.mcp.json (and parent folders), <config>/skills/<skill>/SKILL.md
//	agy      <home>/.gemini/config/mcp_config.json, <home>/.gemini/antigravity/mcp_config.json,
//	         <home>/.gemini/config/plugins/*/plugin.json, <home>/.gemini/config/skills/<skill>/SKILL.md
//	codex    <home>/.codex/config.toml or $CODEX_HOME/config.toml, <cwd>/.codex/config.toml, skills/<skill>/SKILL.md
//	grok     <home>/.grok/config.toml, <cwd>/.grok/config.toml
//	cursor   <home>/.cursor/mcp.json, <cwd>/.cursor/mcp.json
//	pi       <home>/.pi/agent or $PI_CODING_AGENT_DIR: mcp.json, mcp-adapter.json, settings.json, extensions/ (names only),
//	         skills/<skill>/SKILL.md; <cwd>/.pi/mcp.json
//	opencode $XDG_CONFIG_HOME/opencode/{opencode.json,opencode.jsonc,config.json} or ~/.config/opencode, $OPENCODE_CONFIG,
//	         <cwd>/opencode.json and opencode.jsonc
//	shared   <home>/.agents/skills/<skill>/SKILL.md
//
// Skill files are only stat'ed. Nothing else is opened.

// scanClaude reads Claude Code's MCP entries, plugins and skill.
func (s *scanner) scanClaude(h *Harness) {
	dir, overridden := s.configDir(h, "CLAUDE_CONFIG_DIR", s.home(".claude"))
	if dir == "" {
		return
	}
	h.ConfigDir = dir
	claudeJSON := s.home(".claude.json")
	if overridden {
		claudeJSON = filepath.Join(dir, ".claude.json")
	}
	h.UserFiles = []string{claudeJSON}

	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
		Projects   map[string]struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		} `json:"projects"`
	}
	if s.readJSON(h, claudeJSON, &doc, false) {
		s.record(h, ScopeUser, claudeJSON, jsonEntries(doc.MCPServers))
		for _, key := range s.cwdKeys() {
			if project, ok := doc.Projects[key]; ok {
				s.record(h, ScopeLocal, claudeJSON, jsonEntries(project.MCPServers))
				break
			}
		}
	}
	for _, path := range s.projectFiles(".mcp.json") {
		var f struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		if s.readJSON(h, path, &f, false) {
			s.record(h, ScopeProject, path, jsonEntries(f.MCPServers))
		}
	}

	settings := filepath.Join(dir, "settings.json")
	var st struct {
		MCPServers     map[string]json.RawMessage `json:"mcpServers"`
		EnabledPlugins map[string]json.RawMessage `json:"enabledPlugins"`
	}
	if s.readJSON(h, settings, &st, false) {
		legacy := jsonEntries(st.MCPServers)
		if _, ok := legacy[s.p.ServerKey]; ok {
			s.add(h, CodeLegacySettingsServers, SeverityWarn, settings, s.p.ServerKey+" is listed under mcpServers in "+settings+". That is not where claude mcp add writes it, and current Claude Code reads MCP servers from "+filepath.Base(claudeJSON)+" and .mcp.json, so this entry may be ignored")
		}
		s.record(h, ScopeLegacy, settings, legacy)
		s.addEnabledPlugins(h, settings, st.EnabledPlugins)
	}
	local := filepath.Join(dir, "settings.local.json")
	var stLocal struct {
		EnabledPlugins map[string]json.RawMessage `json:"enabledPlugins"`
	}
	if s.readJSON(h, local, &stLocal, false) {
		s.addEnabledPlugins(h, local, stLocal.EnabledPlugins)
	}
	var installed struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	installedPath := filepath.Join(dir, "plugins", "installed_plugins.json")
	if s.readJSON(h, installedPath, &installed, false) {
		for name := range installed.Plugins {
			s.addCompeting(h, name, "plugin", installedPath)
		}
	}

	if overridden {
		s.noteIgnoredDefault(h, "CLAUDE_CONFIG_DIR", s.home(".claude.json"), claudeJSON, func(path string) bool {
			var d struct {
				MCPServers map[string]json.RawMessage `json:"mcpServers"`
			}
			quiet := &Harness{}
			return s.readJSON(quiet, path, &d, false) && hasEntry(jsonEntries(d.MCPServers), s.p.ServerKey)
		})
	}
	s.addSkill(h, s.skillPath(filepath.Join(dir, "skills")))
}

// addEnabledPlugins records the plugins that a settings file enables as competing, when their names match.
func (s *scanner) addEnabledPlugins(h *Harness, source string, plugins map[string]json.RawMessage) {
	names := make([]string, 0, len(plugins))
	for name, raw := range plugins {
		if v, ok := jsonBool(raw); ok && !v {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s.addCompeting(h, name, "plugin", source)
	}
}

// hasEntry reports whether entries holds key.
func hasEntry(entries map[string]entry, key string) bool {
	_, ok := entries[key]
	return ok
}

// noteIgnoredDefault adds config_dir_env_ignores_default when a folder variable moved the configuration away from a
// default file that still holds the product's entry. holds reads the default file quietly.
func (s *scanner) noteIgnoredDefault(h *Harness, envName, defaultFile, usedFile string, holds func(path string) bool) {
	if defaultFile == "" || defaultFile == usedFile || !holds(defaultFile) {
		return
	}
	s.add(h, CodeConfigDirIgnoresDefault, SeverityInfo, defaultFile, envName+" points the tool at "+usedFile+", so the "+s.p.ServerKey+" entry in "+defaultFile+" is not read")
}

// cwdKeys returns the spellings of the caller's folder that a tool may use as a project key: the folder, and the folder
// with symbolic links resolved.
func (s *scanner) cwdKeys() []string {
	if s.env.Cwd == "" {
		return nil
	}
	keys := []string{s.env.Cwd}
	if resolved, err := filepath.EvalSymlinks(s.env.Cwd); err == nil && resolved != s.env.Cwd {
		keys = append(keys, resolved)
	}
	return keys
}

// projectFiles returns name inside the caller's folder and its parent folders, nearest first, stopping before the home
// folder (whose per-user files are read separately) and at the file system root.
func (s *scanner) projectFiles(name string) []string {
	if s.env.Cwd == "" {
		return nil
	}
	var files []string
	dir := filepath.Clean(s.env.Cwd)
	for range 16 {
		if s.env.Home != "" && dir == filepath.Clean(s.env.Home) {
			break
		}
		files = append(files, filepath.Join(dir, name))
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return files
}

// scanAgy reads Antigravity's MCP entries, plugins and skills.
func (s *scanner) scanAgy(h *Harness) {
	configDir := s.home(".gemini", "config")
	if configDir == "" {
		return
	}
	h.ConfigDir = configDir
	cli := filepath.Join(configDir, "mcp_config.json")
	h.UserFiles = []string{cli}
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if s.readJSON(h, cli, &doc, false) {
		s.record(h, ScopeUser, cli, jsonEntries(doc.MCPServers))
	}

	desktop := s.home(".gemini", "antigravity", "mcp_config.json")
	if _, err := os.Lstat(desktop); err == nil && !sameFile(desktop, cli) {
		var d struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		s.add(h, CodeDesktopConfigNotLinked, SeverityInfo, desktop, desktop+" is a separate file from "+cli+", so the Antigravity desktop app and the CLI do not share MCP servers")
		if s.readJSON(h, desktop, &d, false) {
			s.record(h, ScopeDesktop, desktop, jsonEntries(d.MCPServers))
		}
	}

	pluginsDir := filepath.Join(configDir, "plugins")
	if entries, err := os.ReadDir(pluginsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			manifest := filepath.Join(pluginsDir, e.Name(), "plugin.json")
			var p struct {
				Name string `json:"name"`
			}
			quiet := &Harness{}
			name := e.Name()
			if s.readJSON(quiet, manifest, &p, false) && p.Name != "" {
				name = p.Name
			}
			s.addCompeting(h, name, "plugin", manifest)
		}
	}
	s.addSkill(h, s.skillPath(filepath.Join(configDir, "skills")))
	s.addSkill(h, s.skillPath(s.home(".agents", "skills")))
}

// isUserFile reports whether path is one of the files that hold h's user-scope entry, by name or because it is the same
// file. Run from the home folder, the "project" file of a tool is its user file, and must not be read as a second scope.
func (s *scanner) isUserFile(h *Harness, path string) bool {
	for _, user := range h.UserFiles {
		if user == path || sameFile(user, path) {
			return true
		}
	}
	return false
}

// sameFile reports whether a and b are the same file once symbolic links are followed.
func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

// scanCodex reads Codex CLI's MCP entries, plugins and skills.
func (s *scanner) scanCodex(h *Harness) {
	dir, overridden := s.configDir(h, "CODEX_HOME", s.home(".codex"))
	if dir == "" {
		return
	}
	h.ConfigDir = dir
	config := filepath.Join(dir, "config.toml")
	h.UserFiles = []string{config}
	if doc := s.readTOML(h, config); doc != nil {
		s.record(h, ScopeUser, config, tomlEntries(doc))
		s.addTOMLPlugins(h, config, doc)
	}
	if project := filepath.Join(s.env.Cwd, ".codex", "config.toml"); s.env.Cwd != "" && !s.isUserFile(h, project) {
		if doc := s.readTOML(h, project); doc != nil {
			s.record(h, ScopeProject, project, tomlEntries(doc))
		}
	}
	if overridden {
		defaultFile := s.home(".codex", "config.toml")
		s.noteIgnoredDefault(h, "CODEX_HOME", defaultFile, config, func(path string) bool {
			doc := s.readTOML(&Harness{}, path)
			return doc != nil && hasEntry(tomlEntries(doc), s.p.ServerKey)
		})
		// Codex drops <home>/.codex/skills when CODEX_HOME is set, and reads $CODEX_HOME/skills instead.
		stray := s.skillPath(s.home(".codex", "skills"))
		if info, err := os.Stat(stray); err == nil && info.Mode().IsRegular() {
			s.add(h, CodeSkillLocationIgnored, SeverityWarn, stray, "the skill in "+stray+" is not read, because CODEX_HOME moves Codex's skills to "+filepath.Join(dir, "skills"))
		}
	}
	s.addSkill(h, s.skillPath(filepath.Join(dir, "skills")))
	s.addSkill(h, s.skillPath(s.home(".agents", "skills")))
}

// addTOMLPlugins records the enabled plugins of a Codex or Grok configuration as competing, when their names match.
func (s *scanner) addTOMLPlugins(h *Harness, source string, doc map[string]any) {
	plugins, _ := doc["plugins"].(map[string]any)
	names := make([]string, 0, len(plugins))
	for name, v := range plugins {
		if t, ok := v.(map[string]any); ok {
			if enabled, ok := t["enabled"].(bool); ok && !enabled {
				continue
			}
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s.addCompeting(h, name, "plugin", source)
	}
}

// scanGrok reads Grok Build's MCP entries. Grok reads the shared .agents skills folder.
func (s *scanner) scanGrok(h *Harness) {
	dir := s.home(".grok")
	if dir == "" {
		return
	}
	h.ConfigDir = dir
	config := filepath.Join(dir, "config.toml")
	h.UserFiles = []string{config}
	if doc := s.readTOML(h, config); doc != nil {
		s.record(h, ScopeUser, config, tomlEntries(doc))
		s.addTOMLPlugins(h, config, doc)
	}
	if project := filepath.Join(s.env.Cwd, ".grok", "config.toml"); s.env.Cwd != "" && !s.isUserFile(h, project) {
		if doc := s.readTOML(h, project); doc != nil {
			s.record(h, ScopeProject, project, tomlEntries(doc))
		}
	}
	s.addSkill(h, s.skillPath(s.home(".agents", "skills")))
}

// scanCursor reads Cursor's MCP file, which Grok Build also reads. Cursor counts as installed when its folder exists,
// because setup writes the file there when the grok command is missing.
func (s *scanner) scanCursor(h *Harness) {
	dir := s.home(".cursor")
	if dir == "" {
		return
	}
	h.ConfigDir = dir
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		h.Installed = true
	}
	mcp := filepath.Join(dir, "mcp.json")
	h.UserFiles = []string{mcp}
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if s.readJSON(h, mcp, &doc, false) {
		s.record(h, ScopeUser, mcp, jsonEntries(doc.MCPServers))
	}
	if project := filepath.Join(s.env.Cwd, ".cursor", "mcp.json"); s.env.Cwd != "" && !s.isUserFile(h, project) {
		var p struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		if s.readJSON(h, project, &p, false) {
			s.record(h, ScopeProject, project, jsonEntries(p.MCPServers))
		}
	}
	s.addSkill(h, s.skillPath(s.home(".agents", "skills")))
}

// scanPi reads Pi's MCP entries, the pi-mcp-adapter package that can replace them, extensions and skills.
func (s *scanner) scanPi(h *Harness) {
	dir, overridden := s.configDir(h, "PI_CODING_AGENT_DIR", s.home(".pi", "agent"))
	if dir == "" {
		return
	}
	h.ConfigDir = dir
	mcp := filepath.Join(dir, "mcp.json")
	h.UserFiles = []string{mcp}
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if s.readJSON(h, mcp, &doc, false) {
		s.record(h, ScopeUser, mcp, jsonEntries(doc.MCPServers))
	}
	if project := filepath.Join(s.env.Cwd, ".pi", "mcp.json"); s.env.Cwd != "" && !s.isUserFile(h, project) {
		var p struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		if s.readJSON(h, project, &p, false) {
			s.record(h, ScopeProject, project, jsonEntries(p.MCPServers))
		}
	}

	settings := filepath.Join(dir, "settings.json")
	var st struct {
		Packages   []json.RawMessage `json:"packages"`
		Extensions []json.RawMessage `json:"extensions"`
	}
	adapterInstalled := false
	adapterLegacyPin := false
	if s.readJSON(h, settings, &st, false) {
		for _, raw := range append(append([]json.RawMessage{}, st.Packages...), st.Extensions...) {
			name := packageName(raw)
			if strings.HasPrefix(strings.TrimSpace(name), "-") {
				continue
			}
			if strings.Contains(strings.ToLower(name), "pi-mcp-adapter") {
				adapterInstalled = true
				if major, ok := piMCPAdapterVersionPin(name); ok && major < 5 {
					adapterLegacyPin = true
				}
				continue
			}
			s.addCompeting(h, name, "plugin", settings)
		}
	}
	h.PiMCPAdapterInstalled = adapterInstalled
	if adapterInstalled {
		s.checkPiAdapter(h, dir, mcp, adapterLegacyPin)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "extensions")); err == nil {
		for _, e := range entries {
			s.addCompeting(h, strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())), "plugin", filepath.Join(dir, "extensions", e.Name()))
		}
	}
	if overridden {
		defaultFile := s.home(".pi", "agent", "mcp.json")
		s.noteIgnoredDefault(h, "PI_CODING_AGENT_DIR", defaultFile, mcp, func(path string) bool {
			var d struct {
				MCPServers map[string]json.RawMessage `json:"mcpServers"`
			}
			return s.readJSON(&Harness{}, path, &d, false) && hasEntry(jsonEntries(d.MCPServers), s.p.ServerKey)
		})
	}
	if s.env.GOOS == "darwin" && h.Installed {
		if _, ok := s.lookIn(s.pathDirs(), "node"); !ok {
			s.add(h, CodeNodeNotOnPath, SeverityWarn, "", "pi starts through node, which no folder of PATH holds. A program started from the macOS desktop gets PATH=/usr/bin:/bin and cannot start pi (exit status 127)")
		}
	}
	s.addSkill(h, s.skillPath(filepath.Join(dir, "skills")))
	s.addSkill(h, s.skillPath(s.home(".agents", "skills")))
}

// piMCPAdapterVersionPin extracts the pinned major version after "pi-mcp-adapter@", accepting
// optional semver prefixes (v, ^, ~, =). Returns (0, false) when unpinned or non-numeric.
func piMCPAdapterVersionPin(spec string) (int, bool) {
	_, rest, ok := strings.Cut(strings.ToLower(spec), "pi-mcp-adapter")
	if !ok {
		return 0, false
	}
	if !strings.HasPrefix(rest, "@") {
		return 0, false
	}
	ver := strings.TrimLeft(rest[1:], "v^~=")
	end := 0
	for end < len(ver) && ver[end] >= '0' && ver[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	if end < len(ver) && ver[end] != '.' && ver[end] != '-' && ver[end] != '+' {
		return 0, false
	}
	major, err := strconv.Atoi(ver[:end])
	if err != nil {
		return 0, false
	}
	return major, true
}

// checkPiAdapter inspects pi-mcp-adapter's configuration and reports how it interacts with Pi's
// mcp.json. pi-mcp-adapter >= 5.0 reads mcp.json unless PI_MCP_CONFIG_MODE=exclusive is set,
// translating exposure "direct" and "deferred" into first-class/search-activated tools and leaving
// empty/"codemode" behind the mcp proxy; older < 5.0 releases ignore mcp.json completely.
func (s *scanner) checkPiAdapter(h *Harness, dir, mcp string, legacyPin bool) {
	adapter := filepath.Join(dir, "mcp-adapter.json")
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	listed := false
	if s.readJSON(h, adapter, &doc, false) {
		entries := jsonEntries(doc.MCPServers)
		listed = hasEntry(entries, s.p.ServerKey)
		s.record(h, ScopeAdapter, adapter, entries)
	}
	if listed {
		return
	}
	if strings.EqualFold(s.getenv("PI_MCP_CONFIG_MODE"), "exclusive") {
		s.add(h, CodeShadowedByPiMCPAdapter, SeverityWarn, adapter,
			"the pi-mcp-adapter package is installed with PI_MCP_CONFIG_MODE=exclusive, so Pi sessions read only "+adapter+" and ignore "+mcp+", and "+s.p.ServerKey+" is not listed there. Unset PI_MCP_CONFIG_MODE or add "+s.p.ServerKey+" in /mcp-adapter")
		return
	}
	if legacyPin {
		s.add(h, CodeShadowedByPiMCPAdapter, SeverityWarn, adapter,
			"the pi-mcp-adapter package is installed (older than 5.0), so Pi sessions read "+adapter+" and ignore "+mcp+", and "+s.p.ServerKey+" is not listed there. Upgrade pi-mcp-adapter to 5.0 or newer, or add "+s.p.ServerKey+" in /mcp-adapter")
		return
	}
	user := h.User()
	if user != nil {
		switch strings.ToLower(strings.TrimSpace(user.Exposure)) {
		case "direct", "deferred", "hidden":
			return
		}
		s.add(h, CodeShadowedByPiMCPAdapter, SeverityWarn, adapter,
			"the pi-mcp-adapter package is installed: pi-mcp-adapter 5.0+ reads "+mcp+", where "+s.p.ServerKey+" uses proxy-only exposure (codemode is not auto-enabled), while older releases (< 5.0) ignore "+mcp+". Run "+s.p.Binary+" setup --harness pi --pi-exposure direct (or deferred) or configure it in /mcp-adapter")
		return
	}
	s.add(h, CodeShadowedByPiMCPAdapter, SeverityInfo, adapter,
		"the pi-mcp-adapter package is installed: pi-mcp-adapter 5.0+ reads "+mcp+" (use --pi-exposure direct or deferred for first-class tools), while older releases (< 5.0) read only "+adapter)
}

// packageName returns the name of a Pi settings package or extension entry, which is a string or an object with a source.
func packageName(raw json.RawMessage) string {
	if name := jsonString(raw); name != "" {
		return name
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	if name := jsonString(obj["source"]); name != "" {
		return name
	}
	return jsonString(obj["name"])
}

// scanOpencode reads opencode's global and project configuration. opencode 2 lists servers under mcp.servers, and older
// releases list them directly under mcp; both are read.
func (s *scanner) scanOpencode(h *Harness) {
	base := s.getenv("XDG_CONFIG_HOME")
	if base == "" || !filepath.IsAbs(base) {
		base = s.home(".config")
	}
	if base != "" {
		dir := filepath.Join(base, "opencode")
		h.ConfigDir = dir
		for _, name := range []string{"opencode.json", "opencode.jsonc", "config.json"} {
			path := filepath.Join(dir, name)
			h.UserFiles = append(h.UserFiles, path)
			s.readOpencodeFile(h, path, ScopeUser)
		}
	}
	if explicit := s.getenv("OPENCODE_CONFIG"); explicit != "" && filepath.IsAbs(explicit) {
		h.UserFiles = append(h.UserFiles, explicit)
		s.readOpencodeFile(h, explicit, ScopeUser)
	}
	if s.env.Cwd != "" {
		for _, name := range []string{"opencode.json", "opencode.jsonc"} {
			if project := filepath.Join(s.env.Cwd, name); !s.isUserFile(h, project) {
				s.readOpencodeFile(h, project, ScopeProject)
			}
		}
	}
	s.addSkill(h, s.skillPath(s.home(".agents", "skills")))
}

// readOpencodeFile records the MCP entries of one opencode configuration file.
func (s *scanner) readOpencodeFile(h *Harness, path, scope string) {
	var doc struct {
		MCP map[string]json.RawMessage `json:"mcp"`
	}
	if !s.readJSON(h, path, &doc, true) {
		return
	}
	entries := map[string]entry{}
	for name, raw := range doc.MCP {
		if name == "servers" {
			var nested map[string]json.RawMessage
			if json.Unmarshal(raw, &nested) == nil {
				for n, def := range nested {
					entries[n] = entryFromJSON(def)
				}
				continue
			}
		}
		entries[name] = entryFromJSON(raw)
	}
	s.record(h, scope, path, entries)
}
