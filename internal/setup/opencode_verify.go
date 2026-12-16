package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
)

// opencode 2 reads MCP servers from mcp.servers, while older opencode 1 releases accept only server
// names directly under mcp and reject the whole file otherwise ("Invalid input mcp.servers.type").
// A machine can carry both, sharing one global config, so setup checks the config with every
// opencode copy it finds after "opencode mcp add" and restores the previous file if any copy cannot
// read it.

// opencodeConfigFiles returns the global opencode config files that "opencode mcp add --global" may write.
func opencodeConfigFiles(env Env) []string {
	base := strings.TrimSpace(env.getenv("XDG_CONFIG_HOME"))
	if base == "" {
		base = filepath.Join(env.Home, ".config")
	}
	dir := filepath.Join(base, "opencode")
	return []string{
		filepath.Join(dir, "opencode.json"),
		filepath.Join(dir, "opencode.jsonc"),
		filepath.Join(dir, "config.json"),
	}
}

// fileSnapshot is the state of one file before setup changed it.
type fileSnapshot struct {
	path   string
	data   []byte
	mode   fs.FileMode
	exists bool
}

func snapshotFiles(paths []string) ([]fileSnapshot, error) {
	snaps := make([]fileSnapshot, 0, len(paths))
	for _, p := range paths {
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			snaps = append(snaps, fileSnapshot{path: p})
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", p)
		}
		data, err := os.ReadFile(p) //nolint:gosec // G304: the user's own opencode config file.
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, fileSnapshot{path: p, data: data, mode: info.Mode().Perm(), exists: true})
	}
	return snaps, nil
}

// restoreFiles puts every snapshotted file back as it was: rewritten when it existed, removed when it did not.
func restoreFiles(snaps []fileSnapshot) error {
	var errs []error
	for _, s := range snaps {
		if !s.exists {
			if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		current, err := os.ReadFile(s.path)
		if err == nil && string(current) == string(s.data) {
			continue
		}
		if err := os.WriteFile(s.path, s.data, s.mode); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// opencodeInstallPaths are the places opencode installers put the binary besides PATH.
func opencodeInstallPaths(env Env) []string {
	paths := []string{
		"/opt/homebrew/bin/opencode",
		"/usr/local/bin/opencode",
		"/usr/bin/opencode",
	}
	if env.Home != "" {
		paths = append(paths,
			filepath.Join(env.Home, ".opencode", "bin", "opencode"),
			filepath.Join(env.Home, ".bun", "bin", "opencode"),
			filepath.Join(env.Home, ".local", "bin", "opencode"),
			filepath.Join(env.Home, ".npm-global", "bin", "opencode"),
		)
	}
	return paths
}

// opencodeBinaries returns pathBin and every other distinct opencode executable in the usual install places.
func opencodeBinaries(env Env, pathBin string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		key := p
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			key = resolved
		}
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}
	add(pathBin)
	for _, p := range opencodeInstallPaths(env) {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			add(p)
		}
	}
	return out
}

// opencodeMajor returns the major version that "<bin> --version" prints, or 0 when it cannot be read.
func opencodeMajor(ctx context.Context, env Env, dir, bin string) (int, string) {
	res, err := env.runCommand(ctx, dir, bin, []string{"--version"})
	if err != nil || res.ExitCode != 0 {
		return 0, ""
	}
	ver := strings.TrimSpace(stripANSI(res.Stdout))
	match := versionPattern.FindStringSubmatch(ver)
	if match == nil {
		return 0, ver
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, ver
	}
	return major, ver
}

// opencodeConfigArgs returns the command that prints bin's parsed config without starting MCP servers.
// opencode 2 needs --standalone so a running background service with an older view is not asked.
func opencodeConfigArgs(major int) []string {
	if major >= 2 {
		return []string{"debug", "config", "--standalone"}
	}
	return []string{"debug", "config"}
}

// verifyOpencodeReaders checks that every opencode in bins parses the global config and sees the server.
func verifyOpencodeReaders(ctx context.Context, env Env, dir string, bins []string) error {
	for _, bin := range bins {
		major, ver := opencodeMajor(ctx, env, dir, bin)
		res, err := env.runCommand(ctx, dir, bin, opencodeConfigArgs(major))
		if err != nil {
			return fmt.Errorf("could not check the config with opencode at %s: %w", bin, err)
		}
		label := strings.TrimSpace("opencode " + ver)
		if res.ExitCode != 0 {
			return fmt.Errorf("%s at %s cannot read the opencode config (%s); upgrade or remove that opencode and run %s setup again",
				label, bin, firstLines(res.Stdout+res.Stderr, 2), brand.BinaryName)
		}
		found, err := opencodeListsServer(res)
		if err != nil {
			return fmt.Errorf("%s at %s printed a config setup cannot read: %w", label, bin, err)
		}
		if !found {
			return fmt.Errorf("%s at %s does not see %s in the opencode config", label, bin, setupServerName)
		}
	}
	return nil
}

// opencodeListsServer reports whether "opencode debug config" output lists the server, under
// mcp.servers (opencode 2) or directly under mcp (opencode 1).
func opencodeListsServer(res CommandResult) (bool, error) {
	if res.ExitCode != 0 {
		return false, res.describe("opencode debug config failed")
	}
	type mcpHolder struct {
		MCP map[string]json.RawMessage `json:"mcp"`
	}
	has := func(h mcpHolder) bool {
		if _, ok := h.MCP[setupServerName]; ok {
			return true
		}
		var servers map[string]json.RawMessage
		if raw, ok := h.MCP["servers"]; ok && json.Unmarshal(raw, &servers) == nil {
			_, ok := servers[setupServerName]
			return ok
		}
		return false
	}
	out := strings.TrimSpace(stripANSI(res.Stdout))
	if strings.HasPrefix(out, "[") {
		var sources []struct {
			Info mcpHolder `json:"info"`
		}
		if err := json.Unmarshal([]byte(out), &sources); err != nil {
			return false, fmt.Errorf("parse opencode debug config: %w", err)
		}
		for _, s := range sources {
			if has(s.Info) {
				return true, nil
			}
		}
		return false, nil
	}
	var cfg mcpHolder
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return false, fmt.Errorf("parse opencode debug config: %w", err)
	}
	return has(cfg), nil
}

// firstLines returns the first n non-empty lines of s, stripped of ANSI escape sequences, joined with "; ".
func firstLines(s string, n int) string {
	var lines []string
	for line := range strings.SplitSeq(stripANSI(s), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if len(lines) == n {
			break
		}
	}
	return strings.Join(lines, "; ")
}
