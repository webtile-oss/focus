package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/webtile-oss/focus/internal/agentskill"
)

// Values of Options.Skill controlling where setup manages SKILL.md files.
const (
	// SkillScopeUser installs SKILL.md in each harness's user skills directory (default).
	SkillScopeUser = "user"
	// SkillScopeProject installs SKILL.md under Env.Cwd so it can be shared with a repository.
	SkillScopeProject = "project"
	// SkillScopeOff skips writing and removing SKILL.md files.
	SkillScopeOff = "off"
)

// skillMaxSize caps how many bytes setup reads from an existing SKILL.md when checking the managed
// marker. The embedded SKILL.md is only a few kilobytes.
const skillMaxSize = 1 << 20

// Relative agent skills directories under Home (user scope) or Cwd (project scope).
var (
	claudeSkillsDir    = filepath.Join(".claude", "skills")
	agySkillsDir       = filepath.Join(".gemini", "config", "skills")
	codexSkillsDir     = filepath.Join(".codex", "skills")
	agentsSkillsDir    = filepath.Join(".agents", "skills")
	piSkillsDir        = filepath.Join(".pi", "agent", "skills")
	piProjectSkillsDir = filepath.Join(".pi", "skills")
)

// skillDirSpecs defines the canonical order in which skill directories are planned and displayed.
var skillDirSpecs = []string{
	claudeSkillsDir,
	agySkillsDir,
	codexSkillsDir,
	agentsSkillsDir,
	piSkillsDir,
}

// skillTarget is one managed SKILL.md destination confined under base.
type skillTarget struct {
	label      string
	base       string
	relDir     string
	path       string
	createBase bool
}

// skillFileState describes what setup found at a skill path.
type skillFileState int

const (
	// skillStateUnknown is the zero value sentinel so an uninitialized state is never mistaken for absent.
	skillStateUnknown skillFileState = iota
	// skillAbsent means no SKILL.md exists at the path yet.
	skillAbsent
	// skillManaged means the file carries webtile-focus's managed marker.
	skillManaged
	// skillForeign means a non-managed file, symlink, or non-regular entry exists and must not be touched.
	skillForeign
)

// skillFile is the inspected state of one skill file path.
type skillFile struct {
	state  skillFileState
	data   []byte
	perm   fs.FileMode
	reason string
}

// skillFileMode is the mode of a SKILL.md file that setup writes. The file holds no secret, and
// agent tools running under another user or sandbox need to read it.
const skillFileMode fs.FileMode = 0o644

// fileModeMatches reports whether a file that already holds the wanted contents also has the mode setup writes. On
// Windows Go reports only a read-only bit (0666 for a writable file, 0444 for a read-only one), so a POSIX comparison
// with 0644 never matched and every setup run rewrote the file. There only writability is compared.
func fileModeMatches(got, want fs.FileMode, goos string) bool {
	if goos == "windows" {
		return got&0o200 == want&0o200
	}
	return got.Perm() == want.Perm()
}

// planSkills builds setup plans for SKILL.md files matching tools and scope.
func (r setupRun) planSkills(tools []setupTool, scope string) []setupPlan {
	if scope == SkillScopeOff {
		return nil
	}
	targets, reason := r.skillTargets(tools, scope)
	if reason != "" {
		return []setupPlan{{label: "Agent skill", state: setupSkipped, detail: reason}}
	}
	command := r.skillCommand
	if command == "" {
		command = r.command
	}
	if scope == SkillScopeProject {
		command = setupBareCommand
	}
	want := agentskill.Render(command)
	plans := make([]setupPlan, 0, len(targets))
	for _, t := range targets {
		plans = append(plans, r.planSkill(t, want))
	}
	return plans
}

func (r setupRun) envConfigDir(key string) string {
	v := strings.TrimSpace(r.env.getenv(key))
	if v == "" {
		return ""
	}
	if !filepath.IsAbs(v) {
		if r.env.Cwd == "" {
			return ""
		}
		return filepath.Join(r.env.Cwd, v)
	}
	return filepath.Clean(v)
}

// customConfigDir returns the configuration directory for Claude Code, Pi, or Codex when an env
// variable (CLAUDE_CONFIG_DIR, PI_CODING_AGENT_DIR, CODEX_HOME) moves it away from the default,
// with relative values resolved against Env.Cwd.
func (r setupRun) customConfigDir(name string) string {
	var def string
	switch name {
	case "claude":
		def = filepath.Join(r.env.Home, ".claude")
	case "pi":
		def = filepath.Join(r.env.Home, ".pi", "agent")
	case "codex":
		def = filepath.Join(r.env.Home, ".codex")
	default:
		return ""
	}
	h := r.scan.Harness(name)
	if h == nil || h.ConfigDir == "" || h.ConfigDir == def {
		return ""
	}
	return h.ConfigDir
}

func (r setupRun) resolveSkillLocation(tool setupTool, scope, defaultBase string) (base, relDir string, createBase bool) {
	if scope == SkillScopeProject {
		switch tool.name {
		case "agy":
			return defaultBase, agentsSkillsDir, false
		case "pi":
			return defaultBase, piProjectSkillsDir, false
		default:
			return defaultBase, tool.skillDir, false
		}
	}
	if custom := r.customConfigDir(tool.name); custom != "" {
		return custom, "skills", true
	}
	return defaultBase, tool.skillDir, false
}

// skillTargets resolves the unique skill paths for tools in scope. In user scope, a harness counts
// only when installed, except during --undo where all selected harnesses are checked for cleanup.
func (r setupRun) skillTargets(tools []setupTool, scope string) (targets []skillTarget, reason string) {
	base, where := r.env.Home, ""
	if scope == SkillScopeProject {
		base, where = r.env.Cwd, " in this folder"
		if base == "" {
			return nil, "the current folder is unknown"
		}
	} else if base == "" {
		return nil, "the home directory is unknown"
	}

	type readers struct {
		base       string
		relDir     string
		createBase bool
		selected   []string
		installed  []string
	}
	var order []string
	byKey := make(map[string]*readers, len(skillDirSpecs))

	for _, tool := range tools {
		if tool.skillDir == "" {
			continue
		}
		tBase, tRel, createBase := r.resolveSkillLocation(tool, scope, base)
		key := tBase + "\x00" + tRel
		rd := byKey[key]
		if rd == nil {
			rd = &readers{base: tBase, relDir: tRel, createBase: createBase}
			byKey[key] = rd
			order = append(order, key)
		}
		name, _, _ := strings.Cut(tool.label, " (")
		rd.selected = append(rd.selected, name)
		if scope == SkillScopeProject || r.toolInstalled(tool) {
			rd.installed = append(rd.installed, name)
		}
	}

	for _, key := range order {
		rd := byKey[key]
		names := rd.installed
		if len(names) == 0 && r.undo {
			names = rd.selected
		}
		if len(names) == 0 {
			continue
		}
		targets = append(targets, skillTarget{
			label:      "Agent skill for " + strings.Join(names, ", ") + where,
			base:       rd.base,
			relDir:     rd.relDir,
			createBase: rd.createBase,
			path:       filepath.Join(rd.base, rd.relDir, agentskill.Name, agentskill.FileName),
		})
	}
	if len(targets) == 0 {
		return nil, "no agent tool that reads skills was found"
	}
	return targets, ""
}

// userSkillInstalled reports whether a managed SKILL.md exists in tool's user skills directory.
func (r setupRun) userSkillInstalled(tool setupTool) bool {
	if r.env.Home == "" || tool.skillDir == "" {
		return false
	}
	base, relDir, _ := r.resolveSkillLocation(tool, SkillScopeUser, r.env.Home)
	file, err := readSkillFile(base, relDir)
	return err == nil && file.state == skillManaged
}

// toolInstalled reports whether the harness scan found tool, or for Grok Build whether ~/.cursor exists.
func (r setupRun) toolInstalled(tool setupTool) bool {
	if h := r.scan.Harness(tool.name); h != nil && h.Installed {
		return true
	}
	if !tool.cursorFallback || r.env.Home == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(r.env.Home, ".cursor"))
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

// planSkill decides whether to write, rewrite, remove, skip, or leave untouched the SKILL.md at t.path.
func (r setupRun) planSkill(t skillTarget, want []byte) setupPlan {
	p := setupPlan{label: t.label}
	file, err := readSkillFile(t.base, t.relDir)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	switch file.state {
	case skillForeign:
		p.state = setupSkipped
		p.detail = file.reason + ", not touched"
	case skillAbsent:
		if r.undo {
			p.state = setupUnchanged
			p.detail = "not added, nothing to remove"
			return p
		}
		p.state, p.verb = setupChange, "add"
		p.steps = []setupStep{skillWriteStep(t, want, "write")}
	case skillManaged:
		switch {
		case r.undo:
			p.state, p.verb = setupChange, "remove"
			p.steps = []setupStep{skillRemoveStep(t)}
		case bytes.Equal(file.data, want) && fileModeMatches(file.perm, skillFileMode, runtime.GOOS):
			p.state = setupUnchanged
			p.detail = "up to date in " + t.path + ", not touched"
		default:
			p.state, p.verb = setupChange, "update"
			p.steps = []setupStep{skillWriteStep(t, want, "rewrite")}
		}
	case skillStateUnknown:
		return failedPlan(p, "skill state was not determined")
	default:
		return failedPlan(p, fmt.Sprintf("unexpected skill state %d", file.state))
	}
	return p
}

// skillDirSegments splits relDir into validated relative directory segments and appends agentskill.Name.
func skillDirSegments(relDir string) ([]string, error) {
	if relDir == "" || filepath.IsAbs(relDir) {
		return nil, fmt.Errorf("invalid skill directory %q", relDir)
	}
	raw := strings.Split(filepath.ToSlash(relDir), "/")
	segs := make([]string, 0, len(raw)+1)
	for _, seg := range raw {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("invalid skill directory %q", relDir)
		}
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("invalid skill directory %q", relDir)
	}
	segs = append(segs, agentskill.Name)
	return segs, nil
}

// readSkillFile inspects <relDir>/webtile-focus/SKILL.md inside base using os.OpenRoot and
// component-by-component Lstat so setup never follows symlinks or escapes base.
func readSkillFile(base, relDir string) (skillFile, error) {
	dirSegments, err := skillDirSegments(relDir)
	if err != nil {
		return skillFile{}, err
	}
	root, err := os.OpenRoot(base)
	if errors.Is(err, fs.ErrNotExist) {
		return skillFile{state: skillAbsent}, nil
	}
	if err != nil {
		return skillFile{}, fmt.Errorf("could not open %s: %w", base, err)
	}
	defer func() { _ = root.Close() }()
	return inspectSkillInRoot(root, base, dirSegments)
}

// inspectSkillInRoot checks every intermediate directory segment and SKILL.md inside root via Lstat,
// rejecting any symlink or non-directory segment before reading the managed marker.
func inspectSkillInRoot(root *os.Root, base string, dirSegments []string) (skillFile, error) {
	prefix := ""
	for _, seg := range dirSegments {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = filepath.Join(prefix, seg)
		}
		full := filepath.Join(base, prefix)
		info, err := root.Lstat(prefix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return skillFile{state: skillAbsent}, nil
		case err != nil:
			return skillFile{}, fmt.Errorf("could not read %s: %w", full, err)
		case info.Mode()&os.ModeSymlink != 0:
			return skillFile{state: skillForeign, reason: full + " is a link"}, nil
		case !info.IsDir():
			return skillFile{state: skillForeign, reason: full + " is not a folder"}, nil
		}
	}

	skillRel := filepath.Join(prefix, agentskill.FileName)
	fullSkill := filepath.Join(base, skillRel)
	info, err := root.Lstat(skillRel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return skillFile{state: skillAbsent}, nil
	case err != nil:
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullSkill, err)
	case info.Mode()&os.ModeSymlink != 0:
		return skillFile{state: skillForeign, reason: fullSkill + " is a link"}, nil
	case !info.Mode().IsRegular():
		return skillFile{state: skillForeign, reason: fullSkill + " is not a file"}, nil
	}

	f, err := root.Open(skillRel)
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullSkill, err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullSkill, err)
	}
	if !st.Mode().IsRegular() || !os.SameFile(info, st) {
		return skillFile{state: skillForeign, reason: fullSkill + " changed while reading"}, nil
	}

	data, err := io.ReadAll(io.LimitReader(f, skillMaxSize+1))
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullSkill, err)
	}
	if len(data) > skillMaxSize || !agentskill.Managed(data) {
		return skillFile{state: skillForeign, reason: fullSkill + " was not written by setup"}, nil
	}
	return skillFile{state: skillManaged, data: data, perm: st.Mode().Perm()}, nil
}

// skillWriteStep re-verifies inside os.OpenRoot(t.base) that no ancestor or target is foreign
// before atomically writing data.
func skillWriteStep(t skillTarget, data []byte, verb string) setupStep {
	return setupStep{
		show: verb + " " + t.path,
		run: func(context.Context) error {
			dirSegments, err := skillDirSegments(t.relDir)
			if err != nil {
				return err
			}
			if t.createBase {
				if _, stErr := os.Lstat(t.base); errors.Is(stErr, fs.ErrNotExist) {
					if mkErr := os.MkdirAll(t.base, 0o700); mkErr != nil {
						return fmt.Errorf("could not create %s: %w", t.base, mkErr)
					}
				}
			}
			root, err := os.OpenRoot(t.base)
			if err != nil {
				return fmt.Errorf("could not open %s: %w", t.base, err)
			}
			defer func() { _ = root.Close() }()

			file, err := inspectSkillInRoot(root, t.base, dirSegments)
			if err != nil {
				return err
			}
			switch file.state {
			case skillAbsent, skillManaged:
				return writeSkillInRoot(root, t.base, dirSegments, data)
			case skillForeign:
				return fmt.Errorf("not written: %s", file.reason)
			default:
				return fmt.Errorf("not written: unexpected skill state %d", file.state)
			}
		},
	}
}

// writeSkillFile creates missing parent directories segment-by-segment inside os.OpenRoot(base)
// and atomically writes <relDir>/webtile-focus/SKILL.md without following symlinks.
func writeSkillFile(base, relDir string, data []byte) error {
	dirSegments, err := skillDirSegments(relDir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("could not open %s: %w", base, err)
	}
	defer func() { _ = root.Close() }()
	return writeSkillInRoot(root, base, dirSegments, data)
}

// writeSkillInRoot ensures every directory segment exists as a real directory inside root and
// atomically replaces SKILL.md via an exclusive temp file with a crypto/rand suffix.
func writeSkillInRoot(root *os.Root, base string, dirSegments []string, data []byte) error {
	prefix := ""
	for _, seg := range dirSegments {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = filepath.Join(prefix, seg)
		}
		full := filepath.Join(base, prefix)
		info, err := root.Lstat(prefix)
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := root.Mkdir(prefix, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				return mkErr
			}
			info, err = root.Lstat(prefix)
			if err != nil {
				return fmt.Errorf("could not read %s: %w", full, err)
			}
		} else if err != nil {
			return fmt.Errorf("could not read %s: %w", full, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("not written: %s is a link", full)
		}
		if !info.IsDir() {
			return fmt.Errorf("not written: %s is not a folder", full)
		}
	}

	dirRel := prefix
	skillRel := filepath.Join(dirRel, agentskill.FileName)
	fullSkill := filepath.Join(base, skillRel)
	if info, err := root.Lstat(skillRel); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("not written: %s is a link", fullSkill)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("not written: %s is not a file", fullSkill)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not read %s: %w", fullSkill, err)
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("generate temporary skill filename: %w", err)
	}
	tmpRel := filepath.Join(dirRel, "."+agentskill.FileName+"-"+hex.EncodeToString(rnd[:]))
	tmp, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(skillFileMode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(tmpRel, skillRel)
	}
	if err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

// skillRemoveStep deletes a managed SKILL.md inside os.OpenRoot(t.base) and removes its parent
// directory if empty, never following symlinks.
func skillRemoveStep(t skillTarget) setupStep {
	return setupStep{
		show: "delete " + t.path,
		run: func(context.Context) error {
			dirSegments, err := skillDirSegments(t.relDir)
			if err != nil {
				return err
			}
			root, err := os.OpenRoot(t.base)
			if errors.Is(err, fs.ErrNotExist) {
				return errNotAdded
			}
			if err != nil {
				return fmt.Errorf("could not open %s: %w", t.base, err)
			}
			defer func() { _ = root.Close() }()

			file, err := inspectSkillInRoot(root, t.base, dirSegments)
			if err != nil {
				return err
			}
			switch file.state {
			case skillAbsent:
				return errNotAdded
			case skillForeign:
				return fmt.Errorf("not deleted: %s", file.reason)
			case skillManaged:
			default:
				return fmt.Errorf("not deleted: unexpected skill state %d", file.state)
			}

			dirRel := filepath.Join(dirSegments...)
			skillRel := filepath.Join(dirRel, agentskill.FileName)
			if err := root.Remove(skillRel); err != nil {
				return err
			}
			// Keep the folder if other files exist inside it: root.Remove only removes empty dirs.
			_ = root.Remove(dirRel)
			return nil
		},
	}
}
