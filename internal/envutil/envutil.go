// Package envutil sanitizes environment variables for child subprocesses spawned by Webtile Focus.
package envutil

import "strings"

const webtilePrefix = "WEBTILE_"

// blockedGitVars lists Git environment variables that can override repository paths,
// index files, config entries, or hook/diff/SSH commands when running git subprocesses.
var blockedGitVars = map[string]struct{}{
	"GIT_INDEX_FILE":                   {},
	"GIT_WORK_TREE":                    {},
	"GIT_DIR":                          {},
	"GIT_COMMON_DIR":                   {},
	"GIT_OBJECT_DIRECTORY":             {},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
	"GIT_CONFIG_PARAMETERS":            {},
	"GIT_CONFIG_COUNT":                 {},
	"GIT_CONFIG_GLOBAL":                {},
	"GIT_CONFIG_SYSTEM":                {},
	"GIT_CONFIG_NOSYSTEM":              {},
	"GIT_EXTERNAL_DIFF":                {},
	"GIT_SSH":                          {},
	"GIT_SSH_COMMAND":                  {},
	"GIT_ASKPASS":                      {},
	"GIT_EXEC_PATH":                    {},
	"GIT_TEMPLATE_DIR":                 {},
	"GIT_PAGER":                        {},
	"GIT_EDITOR":                       {},
	"GIT_TERMINAL_PROMPT":              {},
}

// namedThirdPartySecrets lists credential variables that do not follow the *_API_KEY naming convention
// but must never reach a language server child process.
var namedThirdPartySecrets = map[string]struct{}{
	"HF_TOKEN":               {},
	"HUGGING_FACE_HUB_TOKEN": {},
}

// CleanChildEnv returns a copy of environ with all WEBTILE_* variables removed
// (case-insensitive on the variable name).
func CleanChildEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key, _, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			out = append(out, kv)
			continue
		}
		if hasWebtilePrefix(key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// CleanLanguageServerEnv returns a copy of environ for a language server child process: all WEBTILE_*
// variables and every third-party service credential (*_API_KEY, *_API_TOKEN, and a few well-known token
// variables) are removed case-insensitively. Language servers analyse source code and never need them.
func CleanLanguageServerEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range CleanChildEnv(environ) {
		key, _, hasEq := strings.Cut(kv, "=")
		if hasEq && isThirdPartySecret(strings.ToUpper(key)) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// SanitizeGitEnv removes WEBTILE_* secrets and dangerous GIT_* override variables
// (case-insensitively), sets GIT_TERMINAL_PROMPT=0, and appends extra entries.
func SanitizeGitEnv(environ []string, extra ...string) []string {
	out := make([]string, 0, len(environ)+len(extra)+1)
	for _, kv := range environ {
		key, _, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			out = append(out, kv)
			continue
		}
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, webtilePrefix) {
			continue
		}
		if isBlockedGitVar(upper) {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0")
	out = append(out, extra...)
	return out
}

// SafeGitArgs returns git arguments prefixed with defensive -c config flags that
// disable fsmonitor daemons, repository hooks, and untracked cache side effects.
func SafeGitArgs(args ...string) []string {
	prefix := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=",
		"-c", "core.untrackedCache=false",
	}
	out := make([]string, 0, len(prefix)+len(args))
	out = append(out, prefix...)
	out = append(out, args...)
	return out
}

func hasWebtilePrefix(key string) bool {
	return len(key) >= len(webtilePrefix) && strings.EqualFold(key[:len(webtilePrefix)], webtilePrefix)
}

func isThirdPartySecret(upperKey string) bool {
	if _, named := namedThirdPartySecrets[upperKey]; named {
		return true
	}
	return strings.HasSuffix(upperKey, "_API_KEY") || strings.HasSuffix(upperKey, "_API_TOKEN")
}

func isBlockedGitVar(upperKey string) bool {
	if _, blocked := blockedGitVars[upperKey]; blocked {
		return true
	}
	return strings.HasPrefix(upperKey, "GIT_CONFIG_KEY_") || strings.HasPrefix(upperKey, "GIT_CONFIG_VALUE_")
}
