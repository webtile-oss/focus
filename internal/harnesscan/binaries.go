package harnesscan

import (
	"os"
	"path/filepath"
	"strings"
)

// fallbackDirs are the folders where installers put agent tools that a minimal PATH may not list. On macOS a program
// started from the desktop gets PATH=/usr/bin:/bin, so Homebrew and per-user folders are the usual places to look.
func (s *scanner) fallbackDirs() []string {
	var dirs []string
	switch s.env.GOOS {
	case "darwin":
		if !s.env.disableSystemFallbacks {
			dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
		}
		dirs = append(dirs, s.home(".local", "bin"), s.home(".gemini", "bin"))
	case "windows":
		// Windows has no fixed folders that every installer uses; PATH is the whole story.
	default:
		dirs = append(dirs, s.home(".local", "bin"))
		if !s.env.disableSystemFallbacks {
			dirs = append(dirs, "/usr/local/bin")
		}
	}
	if s.env.GOOS != "windows" {
		dirs = append(dirs, s.home(".bun", "bin"), s.home(".npm-global", "bin"), s.home(".opencode", "bin"), s.home(".pi", "agent", "bin"))
	}
	return cleanDirs(dirs)
}

// pathDirs returns the absolute folders of PATH, in order, without repeats. A relative folder is skipped, because it
// would name a different place for every caller.
func (s *scanner) pathDirs() []string {
	sep := string(os.PathListSeparator)
	if s.env.GOOS == "windows" {
		sep = ";"
	}
	return cleanDirs(strings.Split(s.env.Getenv("PATH"), sep))
}

// cleanDirs drops empty and relative folders and repeats, keeping the order.
func cleanDirs(dirs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if d == "" || !filepath.IsAbs(d) {
			continue
		}
		d = filepath.Clean(d)
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

// executableNames returns the file names that a lookup of name tries in one folder.
func (s *scanner) executableNames(name string) []string {
	if s.env.GOOS == "windows" && filepath.Ext(name) == "" {
		return []string{name + ".exe", name + ".cmd", name + ".bat", name}
	}
	return []string{name}
}

// isExecutableFile reports whether path is a regular file that the owner can run. On Windows any regular file counts.
func (s *scanner) isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return s.env.GOOS == "windows" || info.Mode().Perm()&0o111 != 0
}

// lookIn returns the first folder of dirs that holds an executable called name, as a path.
func (s *scanner) lookIn(dirs []string, name string) (string, bool) {
	for _, dir := range dirs {
		for _, file := range s.executableNames(name) {
			if path := filepath.Join(dir, file); s.isExecutableFile(path) {
				return path, true
			}
		}
	}
	return "", false
}

// findBinaries records the copies of the tool called name: first those on PATH, in order, then those in the fallback
// folders. Copies that are one file under different links count once. The first copy on PATH is the active one. It adds
// a finding when two different files exist, or when no copy is on PATH.
func (s *scanner) findBinaries(h *Harness, name string) {
	seen := map[string]bool{}
	pathDirs := s.pathDirs()
	onPath := map[string]bool{}
	for _, d := range pathDirs {
		onPath[d] = true
	}
	candidates := append(append([]string{}, pathDirs...), s.fallbackDirs()...)
	for _, dir := range cleanDirs(candidates) {
		path, ok := s.lookIn([]string{dir}, name)
		if !ok {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			resolved = path
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		bin := Binary{Path: path, OnPath: onPath[dir]}
		if resolved != path {
			bin.Resolved = resolved
		}
		if bin.OnPath && !hasActive(h.Binaries) {
			bin.Active = true
		}
		h.Binaries = append(h.Binaries, bin)
	}
	h.Installed = len(h.Binaries) > 0
	if len(h.Binaries) > 1 {
		parts := make([]string, 0, len(h.Binaries))
		for _, b := range h.Binaries {
			parts = append(parts, b.Path+" "+activeNote(b))
		}
		s.add(h, CodeDualInstall, SeverityWarn, h.Binaries[0].Path, name+" is installed more than once: "+strings.Join(parts, "; ")+". The copy that a shell runs may not be the one that was set up")
	}
	if h.Installed && !hasActive(h.Binaries) {
		s.add(h, CodeBinaryOffPath, SeverityInfo, h.Binaries[0].Path, name+" is installed at "+h.Binaries[0].Path+", which is not in PATH; a program that is started without your shell's PATH may not find it")
	}
}

func hasActive(bins []Binary) bool {
	for _, b := range bins {
		if b.Active {
			return true
		}
	}
	return false
}

func activeNote(b Binary) string {
	switch {
	case b.Active:
		return "(found first on PATH)"
	case b.OnPath:
		return "(on PATH, but found later)"
	default:
		return "(not on PATH)"
	}
}

// classifyCommand says what a server's command resolves to, from the file system and PATH alone.
func (s *scanner) classifyCommand(command string) string {
	if command == "" {
		return ""
	}
	hasSep := strings.ContainsRune(command, '/') || (s.env.GOOS == "windows" && strings.ContainsRune(command, '\\'))
	if !hasSep {
		if _, ok := s.lookIn(s.pathDirs(), command); ok {
			return CommandBareOnPath
		}
		if _, ok := s.lookIn(s.fallbackDirs(), command); ok {
			return CommandBareOffPath
		}
		return CommandBareMissing
	}
	if !filepath.IsAbs(command) {
		return CommandRelative
	}
	info, err := os.Stat(command)
	switch {
	case err != nil:
		return CommandMissing
	case !info.Mode().IsRegular():
		return CommandNotExecutable
	case s.env.GOOS != "windows" && info.Mode().Perm()&0o111 == 0:
		return CommandNotExecutable
	default:
		return CommandOK
	}
}
