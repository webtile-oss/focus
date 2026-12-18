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
// but must never reach a language server child process: cloud, forge, package registry and hosting tokens.
// Plain *_TOKEN is not listed as a suffix because CARGO_REGISTRIES_<NAME>_TOKEN is a registry credential
// that a Rust language server may need.
var namedThirdPartySecrets = map[string]struct{}{
	"AWS_SECRET_ACCESS_KEY":     {},
	"AWS_SESSION_TOKEN":         {},
	"GITHUB_TOKEN":              {},
	"GH_TOKEN":                  {},
	"GH_ENTERPRISE_TOKEN":       {},
	"GITHUB_ENTERPRISE_TOKEN":   {},
	"GITLAB_TOKEN":              {},
	"CI_JOB_TOKEN":              {},
	"BITBUCKET_TOKEN":           {},
	"AZURE_CLIENT_SECRET":       {},
	"HF_TOKEN":                  {},
	"HUGGING_FACE_HUB_TOKEN":    {},
	"NPM_TOKEN":                 {},
	"SENTRY_AUTH_TOKEN":         {},
	"VERCEL_TOKEN":              {},
	"NETLIFY_AUTH_TOKEN":        {},
	"DIGITALOCEAN_ACCESS_TOKEN": {},
	"DOCKER_PASSWORD":           {},
}

// thirdPartySecretSuffixes matches credential variables by name suffix, such as ACME_API_KEY or
// MYCLOUD_SESSION_TOKEN, for services whose names are not known in advance.
var thirdPartySecretSuffixes = []string{
	"_API_KEY",
	"_API_TOKEN",
	"_SECRET_ACCESS_KEY",
	"_SESSION_TOKEN",
	"_ACCESS_TOKEN",
	"_AUTH_TOKEN",
	"_CLIENT_SECRET",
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

// goplsName is the name of the Go language server, the only server that keeps goplsForgeTokens.
const goplsName = "gopls"

// goplsForgeTokens are the forge tokens that gopls keeps: when gopls loads a workspace, the Go toolchain may
// fetch private modules with git, and git credential helpers such as "gh auth git-credential" read them.
var goplsForgeTokens = map[string]struct{}{
	"GITHUB_TOKEN": {},
	"GH_TOKEN":     {},
}

// CleanLanguageServerEnv returns a copy of environ for a language server child process: all WEBTILE_*
// variables and every third-party service credential (the suffixes in thirdPartySecretSuffixes and the names
// in namedThirdPartySecrets) are removed case-insensitively. Language servers analyse source code and never
// need them.
func CleanLanguageServerEnv(environ []string) []string {
	return CleanLanguageServerEnvFor("", environ)
}

// CleanLanguageServerEnvFor is CleanLanguageServerEnv for the language server named server, except that
// gopls (and only gopls) keeps GITHUB_TOKEN and GH_TOKEN, which git needs when the Go toolchain fetches
// private modules.
func CleanLanguageServerEnvFor(server string, environ []string) []string {
	keepForgeTokens := server == goplsName
	out := make([]string, 0, len(environ))
	for _, kv := range CleanChildEnv(environ) {
		key, _, hasEq := strings.Cut(kv, "=")
		if hasEq {
			upper := strings.ToUpper(key)
			if _, forge := goplsForgeTokens[upper]; (!keepForgeTokens || !forge) && isThirdPartySecret(upper) {
				continue
			}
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
	for _, suffix := range thirdPartySecretSuffixes {
		if strings.HasSuffix(upperKey, suffix) {
			return true
		}
	}
	return false
}

func isBlockedGitVar(upperKey string) bool {
	if _, blocked := blockedGitVars[upperKey]; blocked {
		return true
	}
	return strings.HasPrefix(upperKey, "GIT_CONFIG_KEY_") || strings.HasPrefix(upperKey, "GIT_CONFIG_VALUE_")
}
