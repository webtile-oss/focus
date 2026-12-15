package envutil

import (
	"slices"
	"testing"
)

func TestCleanChildEnv(t *testing.T) {
	t.Parallel()

	in := []string{
		"PATH=/usr/bin",
		"WEBTILE_FOCUS_AUTH_TOKEN=secret",
		"webtile_scrape_key=secret2",
		"Webtile_Other=1",
		"HOME=/home/user",
		"NOT_WEBTILE_VAR=ok",
	}
	got := CleanChildEnv(in)
	want := []string{
		"PATH=/usr/bin",
		"HOME=/home/user",
		"NOT_WEBTILE_VAR=ok",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CleanChildEnv() = %v, want %v", got, want)
	}
}

func TestCleanLanguageServerEnvStripsServiceCredentials(t *testing.T) {
	t.Parallel()

	in := []string{
		"PATH=/usr/bin",
		"WEBTILE_FOCUS_AUTH_TOKEN=secret",
		"ACME_API_KEY=secret",
		"voyage_api_key=secret",
		"SERVICE_API_TOKEN=secret",
		"HF_TOKEN=secret",
		"HUGGING_FACE_HUB_TOKEN=secret",
		"GOFLAGS=-mod=mod",
		"MONKEY_API_KEYS=not-a-suffix-match",
	}
	got := CleanLanguageServerEnv(in)
	want := []string{
		"PATH=/usr/bin",
		"GOFLAGS=-mod=mod",
		"MONKEY_API_KEYS=not-a-suffix-match",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CleanLanguageServerEnv() = %v, want %v", got, want)
	}
}

func TestCleanChildEnvKeepsServiceCredentials(t *testing.T) {
	t.Parallel()

	// Setup runs harness CLIs that may legitimately authenticate with their own service keys.
	in := []string{"ACME_API_KEY=keep", "WEBTILE_X=drop"}
	got := CleanChildEnv(in)
	if !slices.Equal(got, []string{"ACME_API_KEY=keep"}) {
		t.Fatalf("CleanChildEnv() = %v, want only ACME_API_KEY", got)
	}
}

func TestSanitizeGitEnv(t *testing.T) {
	t.Parallel()

	in := []string{
		"PATH=/usr/bin",
		"WEBTILE_FOCUS_AUTH_TOKEN=secret",
		"webtile_token=secret",
		"GIT_INDEX_FILE=/tmp/bad",
		"git_index_file=/tmp/lower",
		"GIT_CONFIG_PARAMETERS='core.fsmonitor=evil'",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.fsmonitor",
		"GIT_CONFIG_VALUE_0=evil",
		"GIT_COMMON_DIR=/tmp/common",
		"GIT_OBJECT_DIRECTORY=/tmp/obj",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=/tmp/alt",
		"GIT_EXTERNAL_DIFF=evil",
		"GIT_DIR=/tmp/dir",
		"GIT_WORK_TREE=/tmp/wt",
		"GIT_TERMINAL_PROMPT=1",
		"HOME=/home/user",
	}
	got := SanitizeGitEnv(in, "GIT_INDEX_FILE=/safe/idx")
	want := []string{
		"PATH=/usr/bin",
		"HOME=/home/user",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_INDEX_FILE=/safe/idx",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SanitizeGitEnv() = %v, want %v", got, want)
	}
}

func TestSafeGitArgs(t *testing.T) {
	t.Parallel()

	got := SafeGitArgs("rev-parse", "--show-toplevel")
	want := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=",
		"-c", "core.untrackedCache=false",
		"rev-parse", "--show-toplevel",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SafeGitArgs() = %v, want %v", got, want)
	}
}
