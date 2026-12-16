package harnesscan

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

var testProduct = Product{
	Name:      "Webtile Test",
	Binary:    "webtile-test",
	ServerKey: "webtile-test",
	Competing: []string{"firecrawl", "brave-search", "gitnexus"},
}

// box is a fake machine: a home folder, a project folder, a folder on PATH, and the environment.
type box struct {
	t    *testing.T
	root string
	home string
	cwd  string
	bin  string
	vars map[string]string
	goos string
}

func newBox(t *testing.T) *box {
	t.Helper()
	root := t.TempDir()
	b := &box{t: t, root: root, home: filepath.Join(root, "home"), cwd: filepath.Join(root, "work"), bin: filepath.Join(root, "bin"), goos: "linux"}
	for _, d := range []string{b.home, b.cwd, b.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // G301: test folders.
			t.Fatal(err)
		}
	}
	b.vars = map[string]string{"PATH": b.bin}
	return b
}

func (b *box) env() Env {
	vars := b.vars
	return Env{
		Home:                   b.home,
		Cwd:                    b.cwd,
		GOOS:                   b.goos,
		Getenv:                 func(k string) string { return vars[k] },
		disableSystemFallbacks: true,
	}
}

func (b *box) scan() Result { return Scan(testProduct, b.env()) }

// write creates a file with content, and its folders.
func (b *box) write(path, content string) string {
	b.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // G301: test folders.
		b.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec // G306: test files.
		b.t.Fatal(err)
	}
	return path
}

// exe creates an executable file.
func (b *box) exe(path string) string {
	b.t.Helper()
	b.write(path, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(path, 0o755); err != nil { //nolint:gosec // G302: an executable test file.
		b.t.Fatal(err)
	}
	return path
}

// mcpJSON is a Claude-style document with the product's entry running command.
func mcpJSON(command string, extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return fmt.Sprintf(`{"mcpServers":{"webtile-test":{"command":%q,"args":["mcp"]%s}}}`, command, extra)
}

func codesOf(h *Harness) []string {
	seen := map[string]bool{}
	for _, f := range h.Findings {
		seen[f.Code] = true
	}
	codes := make([]string, 0, len(seen))
	for c := range seen {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	return codes
}

func competingNames(h *Harness) []string {
	names := make([]string, 0, len(h.Competing))
	for _, c := range h.Competing {
		names = append(names, c.Kind+":"+c.Name)
	}
	sort.Strings(names)
	return names
}

func harnessOf(t *testing.T, res Result, name string) *Harness {
	t.Helper()
	h := res.Harness(name)
	if h == nil {
		t.Fatalf("no harness %q in the result", name)
	}
	return h
}

func TestScanListsEveryHarnessEvenOnAnEmptyMachine(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	res := b.scan()
	var names []string
	for _, h := range res.Harnesses {
		names = append(names, h.Name)
		if h.Installed || len(h.Servers) > 0 || len(h.Findings) > 0 {
			t.Errorf("%s on an empty machine: installed %v, servers %v, findings %v; want nothing", h.Name, h.Installed, h.Servers, h.Findings)
		}
	}
	want := []string{"claude", "agy", "codex", "grok", "cursor", "pi", "opencode"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("harnesses = %v, want %v", names, want)
	}
	if res.Product != "webtile-test" || res.OS != "linux" {
		t.Fatalf("Product = %q, OS = %q", res.Product, res.OS)
	}
}

func TestScanWithoutHomeOrEnvironmentDoesNotFail(t *testing.T) {
	t.Parallel()
	res := Scan(testProduct, Env{})
	if len(res.Harnesses) != 7 {
		t.Fatalf("got %d harnesses, want 7", len(res.Harnesses))
	}
	if got := Scan(testProduct, Env{GOOS: "darwin"}).OS; got != "darwin" {
		t.Fatalf("OS = %q, want darwin", got)
	}
}

type serverWant struct {
	scope    string
	state    string
	disabled bool
}

type scanCase struct {
	name        string
	goos        string
	vars        map[string]string
	setup       func(b *box)
	harness     string
	wantCodes   []string
	wantServers []serverWant
	wantComp    []string
	check       func(t *testing.T, b *box, h *Harness)
}

func runScanCases(t *testing.T, tests []scanCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.harness+"/"+tt.name, func(t *testing.T) {
			t.Parallel()
			b := newBox(t)
			if tt.goos != "" {
				b.goos = tt.goos
			}
			maps.Copy(b.vars, tt.vars)
			tt.setup(b)
			h := harnessOf(t, b.scan(), tt.harness)
			if got := codesOf(h); !slices.Equal(got, nonNil(tt.wantCodes)) {
				t.Errorf("finding codes = %v, want %v\nfindings: %s", got, tt.wantCodes, describe(h.Findings))
			}
			var servers []serverWant
			for _, s := range h.Servers {
				servers = append(servers, serverWant{s.Scope, s.CommandState, s.Disabled})
			}
			if !reflect.DeepEqual(servers, tt.wantServers) {
				t.Errorf("servers = %+v, want %+v", servers, tt.wantServers)
			}
			if got := competingNames(h); !slices.Equal(got, nonNil(tt.wantComp)) {
				t.Errorf("competing = %v, want %v", got, tt.wantComp)
			}
			if tt.check != nil {
				tt.check(t, b, h)
			}
		})
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	sorted := slices.Clone(s)
	sort.Strings(sorted)
	return sorted
}

func describe(findings []Finding) string {
	var parts []string
	for _, f := range findings {
		parts = append(parts, fmt.Sprintf("[%s %s] %s", f.Severity, f.Code, f.Message))
	}
	return strings.Join(parts, "\n  ")
}

func TestScanClaude(t *testing.T) {
	t.Parallel()
	installed := func(b *box) string { return b.exe(filepath.Join(b.bin, "webtile-test")) }
	userEntry := func(command string) func(b *box) {
		return func(b *box) { b.write(filepath.Join(b.home, ".claude.json"), mcpJSON(command, "")) }
	}
	runScanCases(t, []scanCase{
		{
			name: "user entry with an installed absolute binary", harness: "claude",
			setup: func(b *box) {
				userEntry(installed(b))(b)
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "an absolute command that does not exist is ENOENT", harness: "claude",
			setup:       userEntry("/nonexistent/webtile-test"),
			wantCodes:   []string{CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, false}},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if h.Findings[0].Severity != SeverityError || !strings.Contains(h.Findings[0].Message, "ENOENT") {
					t.Errorf("finding = %+v, want an error that names ENOENT", h.Findings[0])
				}
			},
		},
		{
			name: "a command that is not executable", harness: "claude",
			setup: func(b *box) {
				path := b.write(filepath.Join(b.root, "plain"), "x")
				userEntry(path)(b)
			},
			wantCodes:   []string{CodeCommandNotExecutable},
			wantServers: []serverWant{{ScopeUser, CommandNotExecutable, false}},
		},
		{
			name: "a relative command", harness: "claude",
			setup:       userEntry("./bin/webtile-test"),
			wantCodes:   []string{CodeCommandRelative},
			wantServers: []serverWant{{ScopeUser, CommandRelative, false}},
		},
		{
			name: "a bare command on PATH is fine on Linux", harness: "claude",
			setup: func(b *box) {
				installed(b)
				userEntry("webtile-test")(b)
			},
			wantServers: []serverWant{{ScopeUser, CommandBareOnPath, false}},
		},
		{
			name: "a bare command on PATH is a GUI risk on macOS", harness: "claude", goos: "darwin",
			setup: func(b *box) {
				installed(b)
				userEntry("webtile-test")(b)
			},
			wantCodes:   []string{CodeBareCommandMacOSGUI},
			wantServers: []serverWant{{ScopeUser, CommandBareOnPath, false}},
		},
		{
			name: "a bare command that nothing holds", harness: "claude",
			setup:       userEntry("webtile-test"),
			wantCodes:   []string{CodeCommandNotFound},
			wantServers: []serverWant{{ScopeUser, CommandBareMissing, false}},
		},
		{
			name: "a bare command held only by a fallback folder on macOS", harness: "claude", goos: "darwin",
			setup: func(b *box) {
				b.exe(filepath.Join(b.home, ".local", "bin", "webtile-test"))
				userEntry("webtile-test")(b)
			},
			wantCodes:   []string{CodeCommandNotFound},
			wantServers: []serverWant{{ScopeUser, CommandBareOffPath, false}},
		},
		{
			name: "a disabled entry", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude.json"), mcpJSON(installed(b), `"disabled":true`))
			},
			wantCodes:   []string{CodeServerDisabled},
			wantServers: []serverWant{{ScopeUser, CommandOK, true}},
		},
		{
			name: "enabled false also disables", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude.json"), mcpJSON(installed(b), `"enabled":false`))
			},
			wantCodes:   []string{CodeServerDisabled},
			wantServers: []serverWant{{ScopeUser, CommandOK, true}},
		},
		{
			name: "a local entry for the project folder", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude.json"), fmt.Sprintf(`{"projects":{%q:{"mcpServers":{"webtile-test":{"command":%q}}}}}`, b.cwd, installed(b)))
			},
			wantServers: []serverWant{{ScopeLocal, CommandOK, false}},
		},
		{
			name: "user, local and project entries together", harness: "claude",
			setup: func(b *box) {
				exe := installed(b)
				b.write(filepath.Join(b.home, ".claude.json"), fmt.Sprintf(`{"mcpServers":{"webtile-test":{"command":%q}},"projects":{%q:{"mcpServers":{"webtile-test":{"command":%q}}}}}`, exe, b.cwd, exe))
				b.write(filepath.Join(b.cwd, ".mcp.json"), mcpJSON(exe, ""))
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}, {ScopeLocal, CommandOK, false}, {ScopeProject, CommandOK, false}},
		},
		{
			name: "a project file in a parent folder", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.root, ".mcp.json"), mcpJSON(installed(b), ""))
			},
			wantServers: []serverWant{{ScopeProject, CommandOK, false}},
		},
		{
			name: "an entry in settings.json is legacy", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude", "settings.json"), mcpJSON(installed(b), ""))
			},
			wantCodes:   []string{CodeLegacySettingsServers},
			wantServers: []serverWant{{ScopeLegacy, CommandOK, false}},
		},
		{
			name: "enabled competing plugins are listed and disabled ones are not", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude", "settings.json"), `{"enabledPlugins":{"firecrawl@market":true,"brave-search@market":false,"gopls-lsp@market":true}}`)
			},
			wantCodes: []string{CodeCompetingPlugin},
			wantComp:  []string{"plugin:firecrawl@market"},
		},
		{
			name: "installed plugins are read", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude", "plugins", "installed_plugins.json"), `{"version":2,"plugins":{"gitnexus@market":[{"scope":"user"}]}}`)
			},
			wantCodes: []string{CodeCompetingPlugin},
			wantComp:  []string{"plugin:gitnexus@market"},
		},
		{
			name: "a competing server", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude.json"), `{"mcpServers":{"firecrawl":{"command":"npx"},"other":{"command":"x"}}}`)
			},
			wantCodes: []string{CodeCompetingServer},
			wantComp:  []string{"server:firecrawl"},
		},
		{
			name: "a relative CLAUDE_CONFIG_DIR resolves against the project folder", harness: "claude",
			vars: map[string]string{"CLAUDE_CONFIG_DIR": "./cfg"},
			setup: func(b *box) {
				b.write(filepath.Join(b.cwd, "cfg", ".claude.json"), mcpJSON(installed(b), ""))
			},
			wantCodes:   []string{CodeRelativeConfigDir},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
			check: func(t *testing.T, b *box, h *Harness) {
				t.Helper()
				if h.ConfigDir != filepath.Join(b.cwd, "cfg") {
					t.Errorf("ConfigDir = %q, want %q", h.ConfigDir, filepath.Join(b.cwd, "cfg"))
				}
			},
		},
		{
			name: "an absolute CLAUDE_CONFIG_DIR leaves the default file unread", harness: "claude",
			setup: func(b *box) {
				b.vars["CLAUDE_CONFIG_DIR"] = filepath.Join(b.root, "profile")
				b.write(filepath.Join(b.home, ".claude.json"), mcpJSON(installed(b), ""))
			},
			wantCodes: []string{CodeConfigDirIgnoresDefault},
		},
		{
			name: "invalid JSON is reported without quoting it", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude.json"), `{"mcpServers": SECRET-TOKEN-VALUE`)
			},
			wantCodes: []string{CodeConfigInvalid},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if strings.Contains(h.Findings[0].Message, "SECRET-TOKEN-VALUE") {
					t.Errorf("message %q quotes the file", h.Findings[0].Message)
				}
			},
		},
		{
			name: "the skill file is noted", harness: "claude",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".claude", "skills", "webtile-test", "SKILL.md"), "x")
			},
			check: func(t *testing.T, b *box, h *Harness) {
				t.Helper()
				want := []Skill{{Path: filepath.Join(b.home, ".claude", "skills", "webtile-test", "SKILL.md"), Present: true}}
				if !reflect.DeepEqual(h.Skills, want) {
					t.Errorf("Skills = %+v, want %+v", h.Skills, want)
				}
			},
		},
		{
			name: "a missing skill is noted as absent", harness: "claude",
			setup: func(b *box) { b.write(filepath.Join(b.home, ".claude.json"), "{}") },
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if len(h.Skills) != 1 || h.Skills[0].Present {
					t.Errorf("Skills = %+v, want one absent skill", h.Skills)
				}
			},
		},
	})
}

func TestScanAgy(t *testing.T) {
	t.Parallel()
	cfg := func(b *box) string { return filepath.Join(b.home, ".gemini", "config", "mcp_config.json") }
	runScanCases(t, []scanCase{
		{
			name: "an enabled entry", harness: "agy",
			setup: func(b *box) {
				b.write(cfg(b), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), `"disabled":false`))
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "a disabled entry", harness: "agy",
			setup: func(b *box) {
				b.write(cfg(b), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), `"disabled":true`))
			},
			wantCodes:   []string{CodeServerDisabled},
			wantServers: []serverWant{{ScopeUser, CommandOK, true}},
		},
		{
			name: "a desktop configuration that is a separate file", harness: "agy",
			setup: func(b *box) {
				exe := b.exe(filepath.Join(b.bin, "webtile-test"))
				b.write(cfg(b), mcpJSON(exe, ""))
				b.write(filepath.Join(b.home, ".gemini", "antigravity", "mcp_config.json"), mcpJSON(exe, ""))
			},
			wantCodes:   []string{CodeDesktopConfigNotLinked},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}, {ScopeDesktop, CommandOK, false}},
		},
		{
			name: "a desktop configuration that links to the CLI file is one file", harness: "agy",
			setup: func(b *box) {
				b.write(cfg(b), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), ""))
				link := filepath.Join(b.home, ".gemini", "antigravity", "mcp_config.json")
				if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil { //nolint:gosec // G301: test folders.
					t.Fatal(err)
				}
				if err := os.Symlink(cfg(b), link); err != nil {
					t.Fatal(err)
				}
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "plugins are read by their manifest name", harness: "agy",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".gemini", "config", "plugins", "fc", "plugin.json"), `{"name":"firecrawl-tools"}`)
				b.write(filepath.Join(b.home, ".gemini", "config", "plugins", "gitnexus-plugin", "plugin.json"), `{}`)
				b.write(filepath.Join(b.home, ".gemini", "config", "plugins", "unrelated", "plugin.json"), `{"name":"x"}`)
			},
			wantCodes: []string{CodeCompetingPlugin},
			wantComp:  []string{"plugin:firecrawl-tools", "plugin:gitnexus-plugin"},
		},
		{
			name: "a competing server", harness: "agy",
			setup: func(b *box) {
				b.write(cfg(b), `{"mcpServers":{"brave-search":{"command":"npx"}}}`)
			},
			wantCodes: []string{CodeCompetingServer},
			wantComp:  []string{"server:brave-search"},
		},
		{
			name: "two skill locations are noted", harness: "agy",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".agents", "skills", "webtile-test", "SKILL.md"), "x")
			},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if len(h.Skills) != 2 || h.Skills[0].Present || !h.Skills[1].Present {
					t.Errorf("Skills = %+v, want the Antigravity folder absent and the shared folder present", h.Skills)
				}
			},
		},
	})
}

func TestScanCodex(t *testing.T) {
	t.Parallel()
	userTOML := func(b *box, body string) { b.write(filepath.Join(b.home, ".codex", "config.toml"), body) }
	runScanCases(t, []scanCase{
		{
			name: "an enabled entry", harness: "codex",
			setup: func(b *box) {
				exe := b.exe(filepath.Join(b.bin, "webtile-test"))
				userTOML(b, fmt.Sprintf("[mcp_servers.webtile-test]\ncommand = %q\nargs = [\"mcp\"]\nenv_vars = [\"XDG_RUNTIME_DIR\"]\n", exe))
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "enabled = false and an ENOENT command", harness: "codex",
			setup: func(b *box) {
				userTOML(b, "[mcp_servers.webtile-test]\ncommand = \"/nonexistent/webtile-test\"\nenabled = false\n")
			},
			wantCodes:   []string{CodeServerDisabled, CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, true}},
		},
		{
			name: "a bare command on macOS", harness: "codex", goos: "darwin",
			setup: func(b *box) {
				b.exe(filepath.Join(b.bin, "webtile-test"))
				userTOML(b, "[mcp_servers.webtile-test]\ncommand = \"webtile-test\"\n")
			},
			wantCodes:   []string{CodeBareCommandMacOSGUI},
			wantServers: []serverWant{{ScopeUser, CommandBareOnPath, false}},
		},
		{
			name: "a project configuration", harness: "codex",
			setup: func(b *box) {
				b.write(filepath.Join(b.cwd, ".codex", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \"/nonexistent/x\"\n")
			},
			wantCodes:   []string{CodeCommandMissing},
			wantServers: []serverWant{{ScopeProject, CommandMissing, false}},
		},
		{
			name: "enabled plugins that compete", harness: "codex",
			setup: func(b *box) {
				userTOML(b, "[plugins.\"firecrawl@market\"]\nenabled = true\n[plugins.\"gitnexus@market\"]\nenabled = false\n[plugins.\"gopls-lsp@market\"]\nenabled = true\n")
			},
			wantCodes: []string{CodeCompetingPlugin},
			wantComp:  []string{"plugin:firecrawl@market"},
		},
		{
			name: "a competing server", harness: "codex",
			setup: func(b *box) {
				userTOML(b, "[mcp_servers.firecrawl]\ncommand = \"npx\"\n")
			},
			wantCodes: []string{CodeCompetingServer},
			wantComp:  []string{"server:firecrawl"},
		},
		{
			name: "a relative CODEX_HOME resolves against the project folder", harness: "codex",
			vars: map[string]string{"CODEX_HOME": "codexh"},
			setup: func(b *box) {
				b.write(filepath.Join(b.cwd, "codexh", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \"/nonexistent/x\"\n")
			},
			wantCodes:   []string{CodeRelativeConfigDir, CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, false}},
			check: func(t *testing.T, b *box, h *Harness) {
				t.Helper()
				if h.ConfigDir != filepath.Join(b.cwd, "codexh") {
					t.Errorf("ConfigDir = %q", h.ConfigDir)
				}
			},
		},
		{
			name: "a skill under the default folder is ignored when CODEX_HOME is set", harness: "codex",
			setup: func(b *box) {
				b.vars["CODEX_HOME"] = filepath.Join(b.root, "ch")
				b.write(filepath.Join(b.home, ".codex", "skills", "webtile-test", "SKILL.md"), "x")
			},
			wantCodes: []string{CodeSkillLocationIgnored},
		},
		{
			name: "no ignored-skill finding without CODEX_HOME", harness: "codex",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".codex", "skills", "webtile-test", "SKILL.md"), "x")
			},
			check: func(t *testing.T, b *box, h *Harness) {
				t.Helper()
				if len(h.Skills) != 2 || !h.Skills[0].Present || h.Skills[0].Path != filepath.Join(b.home, ".codex", "skills", "webtile-test", "SKILL.md") {
					t.Errorf("Skills = %+v, want the default Codex skill folder first and present", h.Skills)
				}
			},
		},
		{
			name: "CODEX_HOME leaves the default entry unread", harness: "codex",
			setup: func(b *box) {
				b.vars["CODEX_HOME"] = filepath.Join(b.root, "ch")
				userTOML(b, "[mcp_servers.webtile-test]\ncommand = \"/x\"\n")
			},
			wantCodes: []string{CodeConfigDirIgnoresDefault},
		},
		{
			name: "invalid TOML is reported by line without quoting it", harness: "codex",
			setup: func(b *box) {
				userTOML(b, "a = 1\n[mcp_servers.webtile-test\ncommand = \"SECRET-TOKEN-VALUE\"\n")
			},
			wantCodes: []string{CodeConfigInvalid},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if m := h.Findings[0].Message; strings.Contains(m, "SECRET-TOKEN-VALUE") || !strings.Contains(m, "line 2") {
					t.Errorf("message = %q, want the line and no content", m)
				}
			},
		},
	})
}

func TestScanGrokAndCursor(t *testing.T) {
	t.Parallel()
	runScanCases(t, []scanCase{
		{
			name: "a user entry in config.toml", harness: "grok",
			setup: func(b *box) {
				b.write(filepath.Join(b.home, ".grok", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \"/nonexistent/x\"\n")
			},
			wantCodes:   []string{CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, false}},
		},
		{
			name: "a project entry", harness: "grok",
			setup: func(b *box) {
				b.write(filepath.Join(b.cwd, ".grok", "config.toml"), "[mcp_servers.webtile-test]\nurl = \"https://example.test/mcp\"\n")
			},
			wantServers: []serverWant{{ScopeProject, "", false}},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if h.Servers[0].Transport != "http" || h.Servers[0].Remote != "https://example.test" {
					t.Errorf("server = %+v, want an http entry for https://example.test", h.Servers[0])
				}
			},
		},
		{
			name: "cursor is installed when its folder exists", harness: "cursor",
			setup: func(b *box) {
				if err := os.MkdirAll(filepath.Join(b.home, ".cursor"), 0o755); err != nil { //nolint:gosec // G301: test folders.
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if !h.Installed {
					t.Error("Installed = false, want true for an existing ~/.cursor")
				}
			},
		},
		{
			name: "cursor user and project entries", harness: "cursor",
			setup: func(b *box) {
				exe := b.exe(filepath.Join(b.bin, "webtile-test"))
				b.write(filepath.Join(b.home, ".cursor", "mcp.json"), mcpJSON(exe, ""))
				b.write(filepath.Join(b.cwd, ".cursor", "mcp.json"), mcpJSON(exe, ""))
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}, {ScopeProject, CommandOK, false}},
		},
		{
			name: "cursor is not installed without its folder or binary", harness: "cursor",
			setup: func(*box) {},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if h.Installed {
					t.Error("Installed = true on an empty machine")
				}
			},
		},
	})
}

func TestScanPi(t *testing.T) {
	t.Parallel()
	piDir := func(b *box) string { return filepath.Join(b.home, ".pi", "agent") }
	runScanCases(t, []scanCase{
		{
			name: "an entry with an exposure mode", harness: "pi",
			setup: func(b *box) {
				b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), `"exposure":"direct","description":"x"`))
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if h.Servers[0].Exposure != "direct" {
					t.Errorf("Exposure = %q, want direct", h.Servers[0].Exposure)
				}
			},
		},
		{
			name: "enabled false is disabled", harness: "pi",
			setup: func(b *box) {
				b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON("/nonexistent/webtile-test", `"enabled":false`))
			},
			wantCodes:   []string{CodeServerDisabled, CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, true}},
		},
		{
			name: "pi-mcp-adapter shadows mcp.json", harness: "pi",
			setup: func(b *box) {
				b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), ""))
				b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:pi-mcp-adapter@3.2.0"]}`)
				b.write(filepath.Join(piDir(b), "mcp-adapter.json"), `{"mcpServers":{"other":{"command":"x"}}}`)
			},
			wantCodes:   []string{CodeShadowedByPiMCPAdapter},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "pi-mcp-adapter without an adapter file still shadows", harness: "pi",
			setup: func(b *box) {
				b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), ""))
				b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":[{"source":"npm:pi-mcp-adapter@7.0.1"}]}`)
			},
			wantCodes:   []string{CodeShadowedByPiMCPAdapter},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "an entry listed in the adapter file is not shadowed", harness: "pi",
			setup: func(b *box) {
				exe := b.exe(filepath.Join(b.bin, "webtile-test"))
				b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:pi-mcp-adapter"]}`)
				b.write(filepath.Join(piDir(b), "mcp-adapter.json"), mcpJSON(exe, ""))
			},
			wantServers: []serverWant{{ScopeAdapter, CommandOK, false}},
		},
		{
			name: "competing packages and extensions", harness: "pi",
			setup: func(b *box) {
				b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:gitnexus-pi","npm:other"],"extensions":["./ext/brave-search.ts"]}`)
				b.write(filepath.Join(piDir(b), "extensions", "firecrawl.ts"), "x")
				b.write(filepath.Join(piDir(b), "extensions", "webtile-test.ts"), "x")
			},
			wantCodes: []string{CodeCompetingPlugin},
			wantComp:  []string{"plugin:./ext/brave-search.ts", "plugin:firecrawl", "plugin:npm:gitnexus-pi"},
		},
		{
			name: "a relative PI_CODING_AGENT_DIR", harness: "pi",
			vars: map[string]string{"PI_CODING_AGENT_DIR": "piagent"},
			setup: func(b *box) {
				b.write(filepath.Join(b.cwd, "piagent", "mcp.json"), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), ""))
			},
			wantCodes:   []string{CodeRelativeConfigDir},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "a project entry", harness: "pi",
			setup: func(b *box) {
				b.write(filepath.Join(b.cwd, ".pi", "mcp.json"), mcpJSON(b.exe(filepath.Join(b.bin, "webtile-test")), ""))
			},
			wantServers: []serverWant{{ScopeProject, CommandOK, false}},
		},
		{
			name: "pi on macOS without node on PATH", harness: "pi", goos: "darwin",
			setup: func(b *box) {
				b.exe(filepath.Join(b.bin, "pi"))
			},
			wantCodes: []string{CodeNodeNotOnPath},
		},
		{
			name: "pi on macOS with node on PATH", harness: "pi", goos: "darwin",
			setup: func(b *box) {
				b.exe(filepath.Join(b.bin, "pi"))
				b.exe(filepath.Join(b.bin, "node"))
			},
		},
		{
			name: "pi on Linux does not check node", harness: "pi",
			setup: func(b *box) { b.exe(filepath.Join(b.bin, "pi")) },
		},
	})
}

func TestScanOpencode(t *testing.T) {
	t.Parallel()
	cfgDir := func(b *box) string { return filepath.Join(b.home, ".config", "opencode") }
	runScanCases(t, []scanCase{
		{
			name: "opencode 2 keeps servers under mcp.servers", harness: "opencode",
			setup: func(b *box) {
				exe := b.exe(filepath.Join(b.bin, "webtile-test"))
				b.write(filepath.Join(cfgDir(b), "opencode.json"), fmt.Sprintf(`{"mcp":{"servers":{"webtile-test":{"type":"local","command":[%q,"mcp"]}}}}`, exe))
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "opencode 1 keeps servers directly under mcp", harness: "opencode",
			setup: func(b *box) {
				exe := b.exe(filepath.Join(b.bin, "webtile-test"))
				b.write(filepath.Join(cfgDir(b), "opencode.json"), fmt.Sprintf(`{"mcp":{"webtile-test":{"type":"local","command":[%q,"mcp"],"enabled":true}}}`, exe))
			},
			wantServers: []serverWant{{ScopeUser, CommandOK, false}},
		},
		{
			name: "a JSONC file with comments and trailing commas", harness: "opencode",
			setup: func(b *box) {
				b.write(filepath.Join(cfgDir(b), "opencode.jsonc"), "{\n  // servers\n  \"mcp\": {\n    \"servers\": {\n      \"webtile-test\": { \"type\": \"local\", \"command\": [\"/nonexistent/x\", \"mcp\",], \"enabled\": false, },\n    },\n  },\n}\n")
			},
			wantCodes:   []string{CodeServerDisabled, CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, true}},
		},
		{
			name: "a remote entry keeps only its host", harness: "opencode",
			setup: func(b *box) {
				b.write(filepath.Join(cfgDir(b), "opencode.json"), `{"mcp":{"webtile-test":{"type":"remote","url":"https://user:pw@example.test:8443/mcp?token=abc"}}}`)
			},
			wantServers: []serverWant{{ScopeUser, "", false}},
			check: func(t *testing.T, _ *box, h *Harness) {
				t.Helper()
				if got := h.Servers[0].Remote; got != "https://example.test:8443" {
					t.Errorf("Remote = %q, want the scheme and host only", got)
				}
			},
		},
		{
			name: "XDG_CONFIG_HOME moves the folder", harness: "opencode",
			setup: func(b *box) {
				b.vars["XDG_CONFIG_HOME"] = filepath.Join(b.root, "xdg")
				b.write(filepath.Join(b.root, "xdg", "opencode", "opencode.json"), `{"mcp":{"webtile-test":{"type":"local","command":["/nonexistent/x"]}}}`)
				b.write(filepath.Join(b.home, ".config", "opencode", "opencode.json"), `{"mcp":{"webtile-test":{"type":"local","command":["/other/x"]}}}`)
			},
			wantCodes:   []string{CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, false}},
		},
		{
			name: "a project file", harness: "opencode",
			setup: func(b *box) {
				b.write(filepath.Join(b.cwd, "opencode.json"), `{"mcp":{"webtile-test":{"type":"local","command":["/nonexistent/x"]}}}`)
			},
			wantCodes:   []string{CodeCommandMissing},
			wantServers: []serverWant{{ScopeProject, CommandMissing, false}},
		},
		{
			name: "OPENCODE_CONFIG names one more file", harness: "opencode",
			setup: func(b *box) {
				path := b.write(filepath.Join(b.root, "oc.json"), `{"mcp":{"webtile-test":{"type":"local","command":["/nonexistent/x"]}}}`)
				b.vars["OPENCODE_CONFIG"] = path
			},
			wantCodes:   []string{CodeCommandMissing},
			wantServers: []serverWant{{ScopeUser, CommandMissing, false}},
		},
		{
			name: "a competing server", harness: "opencode",
			setup: func(b *box) {
				b.write(filepath.Join(cfgDir(b), "opencode.json"), `{"mcp":{"firecrawl":{"type":"local","command":["npx"]}}}`)
			},
			wantCodes: []string{CodeCompetingServer},
			wantComp:  []string{"server:firecrawl"},
		},
		{
			name: "invalid JSONC", harness: "opencode",
			setup: func(b *box) {
				b.write(filepath.Join(cfgDir(b), "opencode.json"), `{"mcp": SECRET`)
			},
			wantCodes: []string{CodeConfigInvalid},
		},
	})
}

func TestScanBinaries(t *testing.T) {
	t.Parallel()
	t.Run("a copy on PATH is active", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.exe(filepath.Join(b.bin, "claude"))
		h := harnessOf(t, b.scan(), "claude")
		if !h.Installed || len(h.Binaries) != 1 || !h.Binaries[0].Active || !h.Binaries[0].OnPath {
			t.Fatalf("binaries = %+v, want one active copy on PATH", h.Binaries)
		}
		if len(h.Findings) != 0 {
			t.Fatalf("findings = %s", describe(h.Findings))
		}
	})
	t.Run("one file under two links counts once", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		cellarBin := b.exe(filepath.Join(b.root, "cellar", "claude"))
		other := filepath.Join(b.root, "bin2")
		if err := os.MkdirAll(other, 0o755); err != nil { //nolint:gosec // G301: test folders.
			t.Fatal(err)
		}
		for _, dir := range []string{b.bin, other} {
			if err := os.Symlink(cellarBin, filepath.Join(dir, "claude")); err != nil {
				t.Fatal(err)
			}
		}
		b.vars["PATH"] = b.bin + string(os.PathListSeparator) + other
		h := harnessOf(t, b.scan(), "claude")
		if len(h.Binaries) != 1 || h.HasFinding(CodeDualInstall) {
			t.Fatalf("binaries = %+v, findings = %s; want one copy and no dual install", h.Binaries, describe(h.Findings))
		}
		if h.Binaries[0].Resolved == "" {
			t.Errorf("Resolved is empty for a symbolic link")
		}
	})
	t.Run("two different files are a dual install and the first on PATH is active", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		second := filepath.Join(b.root, "bin2")
		first := b.exe(filepath.Join(b.bin, "codex"))
		other := b.exe(filepath.Join(second, "codex"))
		b.vars["PATH"] = b.bin + string(os.PathListSeparator) + second
		h := harnessOf(t, b.scan(), "codex")
		if !h.HasFinding(CodeDualInstall) || len(h.Binaries) != 2 {
			t.Fatalf("binaries = %+v, findings = %s", h.Binaries, describe(h.Findings))
		}
		if h.Binaries[0].Path != first || !h.Binaries[0].Active || h.Binaries[1].Path != other || h.Binaries[1].Active {
			t.Fatalf("binaries = %+v, want %s active and %s shadowed", h.Binaries, first, other)
		}
		msg := h.Findings[0].Message
		if !strings.Contains(msg, first) || !strings.Contains(msg, other) {
			t.Errorf("message %q does not name both copies", msg)
		}
	})
	t.Run("a copy outside PATH is installed but off PATH on macOS", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.goos = "darwin"
		path := b.exe(filepath.Join(b.home, ".local", "bin", "agy"))
		h := harnessOf(t, b.scan(), "agy")
		if !h.Installed || len(h.Binaries) != 1 || h.Binaries[0].Path != path || h.Binaries[0].OnPath || h.Binaries[0].Active {
			t.Fatalf("binaries = %+v", h.Binaries)
		}
		if got := codesOf(h); !slices.Equal(got, []string{CodeBinaryOffPath}) {
			t.Fatalf("codes = %v, want only binary_off_path", got)
		}
	})
	t.Run("a copy on PATH and one in a fallback folder are a dual install", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.goos = "darwin"
		b.exe(filepath.Join(b.bin, "agy"))
		b.exe(filepath.Join(b.home, ".gemini", "bin", "agy"))
		h := harnessOf(t, b.scan(), "agy")
		if !h.HasFinding(CodeDualInstall) || len(h.Binaries) != 2 || h.Binaries[1].OnPath {
			t.Fatalf("binaries = %+v, findings = %s", h.Binaries, describe(h.Findings))
		}
	})
	t.Run("a relative PATH folder is ignored", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.exe(filepath.Join(b.cwd, "bin", "claude"))
		b.vars["PATH"] = "bin:.:" + b.bin
		if h := harnessOf(t, b.scan(), "claude"); h.Installed {
			t.Fatalf("binaries = %+v, want none from a relative PATH folder", h.Binaries)
		}
	})
	t.Run("a file without the execute bit is not a binary", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.write(filepath.Join(b.bin, "claude"), "x")
		if h := harnessOf(t, b.scan(), "claude"); h.Installed {
			t.Fatalf("binaries = %+v", h.Binaries)
		}
	})
	t.Run("Windows tries the executable suffixes and needs no execute bit", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.goos = "windows"
		b.write(filepath.Join(b.bin, "claude.cmd"), "x")
		if h := harnessOf(t, b.scan(), "claude"); !h.Installed {
			t.Fatal("claude.cmd was not found")
		}
	})
}

func TestScanFilesThatCannotBeUsed(t *testing.T) {
	t.Parallel()
	t.Run("a directory in place of a file", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		if err := os.MkdirAll(filepath.Join(b.home, ".claude.json"), 0o755); err != nil { //nolint:gosec // G301: test folders.
			t.Fatal(err)
		}
		h := harnessOf(t, b.scan(), "claude")
		if got := codesOf(h); !slices.Equal(got, []string{CodeConfigUnreadable}) {
			t.Fatalf("codes = %v", got)
		}
	})
	t.Run("a file over the size limit is not read", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		path := b.write(filepath.Join(b.home, ".claude.json"), "{}")
		if err := os.Truncate(path, MaxFileBytes+1); err != nil {
			t.Fatal(err)
		}
		h := harnessOf(t, b.scan(), "claude")
		if got := codesOf(h); !slices.Equal(got, []string{CodeConfigTooLarge}) {
			t.Fatalf("codes = %v", got)
		}
	})
	t.Run("a file of exactly the size limit is read", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		path := b.write(filepath.Join(b.home, ".claude.json"), "{}")
		if err := os.Truncate(path, MaxFileBytes); err != nil {
			t.Fatal(err)
		}
		h := harnessOf(t, b.scan(), "claude")
		// The padding is NUL bytes, which is not JSON, so the file is read and found invalid, not too large.
		if got := codesOf(h); !slices.Equal(got, []string{CodeConfigInvalid}) {
			t.Fatalf("codes = %v", got)
		}
	})
	t.Run("a byte order mark is accepted", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.write(filepath.Join(b.home, ".cursor", "mcp.json"), "\xef\xbb\xbf"+mcpJSON("/nonexistent/x", ""))
		h := harnessOf(t, b.scan(), "cursor")
		if len(h.Servers) != 1 {
			t.Fatalf("servers = %+v, findings = %s", h.Servers, describe(h.Findings))
		}
	})
	t.Run("a link to a configuration file is followed", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		target := b.write(filepath.Join(b.root, "dotfiles", "mcp.json"), mcpJSON("/nonexistent/x", ""))
		link := filepath.Join(b.home, ".cursor", "mcp.json")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil { //nolint:gosec // G301: test folders.
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if h := harnessOf(t, b.scan(), "cursor"); len(h.Servers) != 1 {
			t.Fatalf("servers = %+v", h.Servers)
		}
	})
	t.Run("a FIFO is not opened", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		makeFIFO(t, filepath.Join(b.home, ".claude.json"))
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.scan()
		}()
		<-done
	})
}

func TestScanResultCarriesNoSecrets(t *testing.T) {
	t.Parallel()
	const (
		envMarker     = "ENV-SECRET-8f3a"
		headerMarker  = "HEADER-SECRET-77b1"
		argMarker     = "ARG-SECRET-12cd"
		urlMarker     = "URL-PASSWORD-9e0f"
		queryMarker   = "QUERY-TOKEN-5d6e"
		accountMarker = "owner@example.test"
		oauthMarker   = "OAUTH-SECRET-0a1b"
	)
	b := newBox(t)
	exe := b.exe(filepath.Join(b.bin, "webtile-test"))
	entry := fmt.Sprintf(`{"command":%q,"args":["mcp","--token",%q],"env":{"API_KEY":%q},"headers":{"Authorization":%q}}`, exe, argMarker, envMarker, headerMarker)
	remote := fmt.Sprintf(`{"type":"http","url":"https://user:%s@example.test/mcp?token=%s","headers":{"Authorization":%q}}`, urlMarker, queryMarker, headerMarker)
	b.write(filepath.Join(b.home, ".claude.json"), fmt.Sprintf(`{"oauthAccount":{"emailAddress":%q,"accessToken":%q},"mcpServers":{"webtile-test":%s,"firecrawl":%s}}`, accountMarker, oauthMarker, entry, remote))
	b.write(filepath.Join(b.home, ".codex", "config.toml"), fmt.Sprintf("[mcp_servers.webtile-test]\ncommand = %q\nargs = [\"mcp\", %q]\nenv = { API_KEY = %q }\nhttp_headers = { Authorization = %q }\n[mcp_servers.brave-search]\nurl = \"https://u:%s@example.test/x?k=%s\"\n", exe, argMarker, envMarker, headerMarker, urlMarker, queryMarker))
	b.write(filepath.Join(b.home, ".gemini", "config", "mcp_config.json"), fmt.Sprintf(`{"mcpServers":{"webtile-test":%s}}`, entry))
	b.write(filepath.Join(b.home, ".pi", "agent", "mcp.json"), fmt.Sprintf(`{"mcpServers":{"webtile-test":%s}}`, entry))
	b.write(filepath.Join(b.home, ".config", "opencode", "opencode.json"), fmt.Sprintf(`{"mcp":{"webtile-test":{"type":"local","command":[%q,%q],"environment":{"K":%q}}}}`, exe, argMarker, envMarker))

	res := b.scan()
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range []string{envMarker, headerMarker, argMarker, urlMarker, queryMarker, accountMarker, oauthMarker} {
		if strings.Contains(text, secret) {
			t.Errorf("the result contains %q", secret)
		}
	}
	for _, name := range []string{"claude", "codex", "agy", "pi", "opencode"} {
		h := harnessOf(t, res, name)
		if h.User() == nil {
			t.Errorf("%s: the product entry was not read", name)
		}
	}
	if comp := harnessOf(t, res, "claude").Competing; len(comp) != 1 || comp[0].Name != "firecrawl" {
		t.Errorf("claude competing = %+v", comp)
	}
}

func TestScanNeverOpensCredentialFiles(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root can open files whatever their mode, so an attempt cannot be detected")
	}
	b := newBox(t)
	credentials := []string{
		filepath.Join(b.home, ".claude", ".credentials.json"),
		filepath.Join(b.home, ".pi", "agent", "auth.json"),
		filepath.Join(b.home, ".codex", "auth.json"),
		filepath.Join(b.home, ".gemini", "antigravity-cli", "antigravity-oauth-token"),
		filepath.Join(b.home, ".grok", "auth.json"),
		filepath.Join(b.home, ".grok", "mcp_credentials.json"),
	}
	for _, path := range credentials {
		b.write(path, "TOKEN")
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
	}
	res := b.scan()
	for _, f := range res.Findings() {
		for _, path := range credentials {
			if strings.Contains(f.Message, path) || f.Path == path {
				t.Errorf("finding %+v is about a credential file, which the scan must not open", f)
			}
		}
	}
	if len(res.Findings()) != 0 {
		t.Errorf("findings = %s, want none: the only files present are credentials", describe(res.Findings()))
	}
}

func TestUserFileProblemIsOnlyAboutUserScopeFiles(t *testing.T) {
	t.Parallel()
	t.Run("an unreadable user file blocks a change", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.write(filepath.Join(b.home, ".pi", "agent", "mcp.json"), `{"mcpServers": broken`)
		h := harnessOf(t, b.scan(), "pi")
		problem := h.UserFileProblem()
		if problem == nil || problem.Code != CodeConfigInvalid || problem.Path != filepath.Join(b.home, ".pi", "agent", "mcp.json") {
			t.Fatalf("UserFileProblem() = %+v, want the invalid mcp.json", problem)
		}
	})
	t.Run("a broken project file does not", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		b.write(filepath.Join(b.cwd, ".mcp.json"), `{"mcpServers": broken`)
		h := harnessOf(t, b.scan(), "claude")
		if !h.HasFinding(CodeConfigInvalid) || h.UserFileProblem() != nil {
			t.Fatalf("findings = %s, UserFileProblem = %+v; want the project file reported but not blocking", describe(h.Findings), h.UserFileProblem())
		}
	})
	t.Run("UserFiles names every harness's file", func(t *testing.T) {
		t.Parallel()
		b := newBox(t)
		res := b.scan()
		want := map[string]string{
			"claude":   filepath.Join(b.home, ".claude.json"),
			"agy":      filepath.Join(b.home, ".gemini", "config", "mcp_config.json"),
			"codex":    filepath.Join(b.home, ".codex", "config.toml"),
			"grok":     filepath.Join(b.home, ".grok", "config.toml"),
			"cursor":   filepath.Join(b.home, ".cursor", "mcp.json"),
			"pi":       filepath.Join(b.home, ".pi", "agent", "mcp.json"),
			"opencode": filepath.Join(b.home, ".config", "opencode", "opencode.json"),
		}
		for name, file := range want {
			h := harnessOf(t, res, name)
			if !slices.Contains(h.UserFiles, file) {
				t.Errorf("%s UserFiles = %v, want it to hold %s", name, h.UserFiles, file)
			}
		}
	})
}

func TestScanReadsForwardedEnvNamesOnly(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.write(filepath.Join(b.home, ".codex", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \"/nonexistent/x\"\nenv_vars = [\"XDG_RUNTIME_DIR\", \"XDG_DATA_HOME\"]\nenv = { SECRET = \"VALUE-9\" }\n")
	h := harnessOf(t, b.scan(), "codex")
	if len(h.Servers) != 1 || !slices.Equal(h.Servers[0].ForwardedEnv, []string{"XDG_RUNTIME_DIR", "XDG_DATA_HOME"}) {
		t.Fatalf("servers = %+v, want the two forwarded names", h.Servers)
	}
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), "VALUE-9") || strings.Contains(string(raw), "SECRET") {
		t.Fatalf("the harness JSON carries an environment entry: %s", raw)
	}
}

// TestProjectFilesThatAreUserFilesAreNotASecondScope covers a scan from the home folder, where a tool's project file is its
// user file: the entry is in the user scope only, and the file is read once.
func TestProjectFilesThatAreUserFilesAreNotASecondScope(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.cwd = b.home
	exe := b.exe(filepath.Join(b.bin, "webtile-test"))
	b.write(filepath.Join(b.home, ".codex", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \""+exe+"\"\n")
	b.write(filepath.Join(b.home, ".grok", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \""+exe+"\"\n")
	b.write(filepath.Join(b.home, ".cursor", "mcp.json"), mcpJSON(exe, ""))
	b.write(filepath.Join(b.home, ".claude.json"), mcpJSON(exe, ""))
	res := b.scan()
	for _, name := range []string{"codex", "grok", "cursor", "claude"} {
		h := harnessOf(t, res, name)
		if len(h.Servers) != 1 || h.Servers[0].Scope != ScopeUser || len(h.OtherScopes()) != 0 {
			t.Errorf("%s servers = %+v, want one user-scope entry and no other scope", name, h.Servers)
		}
	}
	// A real project file in the same tree is still read.
	b2 := newBox(t)
	b2.write(filepath.Join(b2.cwd, ".codex", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \"/x\"\n")
	if h := harnessOf(t, b2.scan(), "codex"); !slices.Equal(scopesOfServers(h), []string{ScopeProject}) {
		t.Errorf("codex servers = %+v, want the project entry", h.Servers)
	}
	// A project file that is a link to the user file is the same file too.
	b3 := newBox(t)
	b3.write(filepath.Join(b3.home, ".codex", "config.toml"), "[mcp_servers.webtile-test]\ncommand = \"/x\"\n")
	if err := os.MkdirAll(filepath.Join(b3.cwd, ".codex"), 0o755); err != nil { //nolint:gosec // G301: test folders.
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b3.home, ".codex", "config.toml"), filepath.Join(b3.cwd, ".codex", "config.toml")); err != nil {
		t.Fatal(err)
	}
	if h := harnessOf(t, b3.scan(), "codex"); !slices.Equal(scopesOfServers(h), []string{ScopeUser}) {
		t.Errorf("codex servers = %+v, want only the user entry for a linked project file", h.Servers)
	}
}

func TestFallbackDirsIncludeSystemDirsByDefaultAndSkipWhenIsolated(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "home")
	darwinDefault := (&scanner{env: Env{Home: home, GOOS: "darwin"}}).fallbackDirs()
	if !slices.Contains(darwinDefault, "/opt/homebrew/bin") || !slices.Contains(darwinDefault, "/usr/local/bin") {
		t.Fatalf("darwin default fallbackDirs = %v, want /opt/homebrew/bin and /usr/local/bin", darwinDefault)
	}
	darwinIsolated := (&scanner{env: Env{Home: home, GOOS: "darwin", disableSystemFallbacks: true}}).fallbackDirs()
	if slices.Contains(darwinIsolated, "/opt/homebrew/bin") || slices.Contains(darwinIsolated, "/usr/local/bin") {
		t.Fatalf("darwin isolated fallbackDirs = %v, must omit host system dirs", darwinIsolated)
	}
	linuxDefault := (&scanner{env: Env{Home: home, GOOS: "linux"}}).fallbackDirs()
	if !slices.Contains(linuxDefault, "/usr/local/bin") {
		t.Fatalf("linux default fallbackDirs = %v, want /usr/local/bin", linuxDefault)
	}
	linuxIsolated := (&scanner{env: Env{Home: home, GOOS: "linux", disableSystemFallbacks: true}}).fallbackDirs()
	if slices.Contains(linuxIsolated, "/usr/local/bin") {
		t.Fatalf("linux isolated fallbackDirs = %v, must omit /usr/local/bin", linuxIsolated)
	}
}

func scopesOfServers(h *Harness) []string {
	scopes := make([]string, 0, len(h.Servers))
	for _, s := range h.Servers {
		scopes = append(scopes, s.Scope)
	}
	return scopes
}
