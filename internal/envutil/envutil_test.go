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

func TestCleanLanguageServerEnvStripsCloudAndForgeCredentials(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		entry string
	}{
		{name: "aws secret access key", entry: "AWS_SECRET_ACCESS_KEY=secret"},
		{name: "aws session token", entry: "AWS_SESSION_TOKEN=secret"},
		{name: "github token", entry: "GITHUB_TOKEN=secret"},
		{name: "github token lower case", entry: "github_token=secret"},
		{name: "gh token", entry: "GH_TOKEN=secret"},
		{name: "gh enterprise token", entry: "GH_ENTERPRISE_TOKEN=secret"},
		{name: "github enterprise token", entry: "GITHUB_ENTERPRISE_TOKEN=secret"},
		{name: "gitlab token", entry: "GITLAB_TOKEN=secret"},
		{name: "ci job token", entry: "CI_JOB_TOKEN=secret"},
		{name: "bitbucket token", entry: "BITBUCKET_TOKEN=secret"},
		{name: "azure client secret", entry: "AZURE_CLIENT_SECRET=secret"},
		{name: "hugging face token", entry: "HF_TOKEN=secret"},
		{name: "hugging face hub token", entry: "HUGGING_FACE_HUB_TOKEN=secret"},
		{name: "npm token", entry: "NPM_TOKEN=secret"},
		{name: "sentry auth token", entry: "SENTRY_AUTH_TOKEN=secret"},
		{name: "vercel token", entry: "VERCEL_TOKEN=secret"},
		{name: "netlify auth token", entry: "NETLIFY_AUTH_TOKEN=secret"},
		{name: "digitalocean access token", entry: "DIGITALOCEAN_ACCESS_TOKEN=secret"},
		{name: "docker password", entry: "DOCKER_PASSWORD=secret"},
		{name: "secret access key suffix", entry: "ACME_SECRET_ACCESS_KEY=secret"},
		{name: "session token suffix", entry: "ACME_SESSION_TOKEN=secret"},
		{name: "access token suffix", entry: "ACME_ACCESS_TOKEN=secret"},
		{name: "auth token suffix", entry: "ACME_AUTH_TOKEN=secret"},
		{name: "client secret suffix", entry: "ACME_CLIENT_SECRET=secret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := CleanLanguageServerEnv([]string{"PATH=/usr/bin", tt.entry}); !slices.Equal(got, []string{"PATH=/usr/bin"}) {
				t.Fatalf("CleanLanguageServerEnv() = %v, want %s removed", got, tt.entry)
			}
		})
	}
}

func TestCleanLanguageServerEnvKeepsNonSecretCloudAndCargoVariables(t *testing.T) {
	t.Parallel()

	in := []string{
		"AWS_ACCESS_KEY_ID=AKIAEXAMPLE",
		"AWS_PROFILE=dev",
		"AWS_REGION=eu-west-1",
		"CARGO_REGISTRIES_PRIVATE_TOKEN=keep-for-cargo-registry",
		"GOPRIVATE=example.com/*",
	}
	if got := CleanLanguageServerEnv(in); !slices.Equal(got, in) {
		t.Fatalf("CleanLanguageServerEnv() = %v, want all %d entries kept", got, len(in))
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

// TestCleanLanguageServerEnvForKeepsForgeTokensOnlyForGopls pins the F-20 decision: gopls keeps GITHUB_TOKEN
// and GH_TOKEN for private-module fetches, and every other server loses them. Other credentials are removed
// for gopls too.
func TestCleanLanguageServerEnvForKeepsForgeTokensOnlyForGopls(t *testing.T) {
	t.Parallel()

	in := []string{
		"PATH=/usr/bin",
		"GITHUB_TOKEN=gh-secret",
		"gh_token=gh-lower",
		"GITLAB_TOKEN=gl-secret",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"ACME_API_KEY=acme",
		"WEBTILE_FOCUS_AUTH_TOKEN=webtile",
	}
	tests := []struct {
		server string
		want   []string
	}{
		{server: "gopls", want: []string{"PATH=/usr/bin", "GITHUB_TOKEN=gh-secret", "gh_token=gh-lower"}},
		{server: "rust-analyzer", want: []string{"PATH=/usr/bin"}},
		{server: "tsgo", want: []string{"PATH=/usr/bin"}},
		{server: "basedpyright-langserver", want: []string{"PATH=/usr/bin"}},
		{server: "clangd", want: []string{"PATH=/usr/bin"}},
		{server: "", want: []string{"PATH=/usr/bin"}},
		{server: "GOPLS", want: []string{"PATH=/usr/bin"}},
	}
	for _, tt := range tests {
		if got := CleanLanguageServerEnvFor(tt.server, in); !slices.Equal(got, tt.want) {
			t.Errorf("CleanLanguageServerEnvFor(%q) = %v, want %v", tt.server, got, tt.want)
		}
	}
	if got := CleanLanguageServerEnv(in); !slices.Equal(got, []string{"PATH=/usr/bin"}) {
		t.Errorf("CleanLanguageServerEnv() = %v, want only PATH", got)
	}
}
