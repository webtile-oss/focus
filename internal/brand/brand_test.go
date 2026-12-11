package brand

import (
	"path/filepath"
	"testing"
)

func TestIdentity(t *testing.T) {
	if MCPServerName() != "webtile-focus" {
		t.Fatalf("MCPServerName() = %q, want webtile-focus", MCPServerName())
	}
	if MCPServerTitle() != "Webtile Focus" {
		t.Fatalf("MCPServerTitle() = %q, want Webtile Focus", MCPServerTitle())
	}
	if EnvPrefix() != "WEBTILE_FOCUS_" {
		t.Fatalf("EnvPrefix() = %q, want WEBTILE_FOCUS_", EnvPrefix())
	}
	if EnvVar("SOCKET") != "WEBTILE_FOCUS_SOCKET" {
		t.Fatalf("EnvVar(SOCKET) = %q", EnvVar("SOCKET"))
	}
	if ScrubEnvPrefix() != "WEBTILE_" {
		t.Fatalf("ScrubEnvPrefix() = %q, want WEBTILE_", ScrubEnvPrefix())
	}
	if got := ToolTitle("Diagnostics"); got != "Webtile Focus Diagnostics" {
		t.Fatalf("ToolTitle(Diagnostics) = %q", got)
	}
	if got := ToolTitle(""); got != "Webtile Focus" {
		t.Fatalf("ToolTitle('') = %q", got)
	}
	if got := DirPath("/run/user/1000", "daemon.sock"); got != filepath.Join("/run/user/1000", "webtile", "focus", "daemon.sock") {
		t.Fatalf("DirPath() = %q", got)
	}
	if got := GoInstallTarget(); got != "github.com/webtile-oss/focus/cmd/webtile-focus@latest" {
		t.Fatalf("GoInstallTarget() = %q", got)
	}
	if got := ReleaseTagPathPrefix(); got != "/webtile-oss/focus/releases/tag/" {
		t.Fatalf("ReleaseTagPathPrefix() = %q", got)
	}
}

func TestCatalogDefensiveCopy(t *testing.T) {
	c1 := Catalog()
	if len(c1) < 2 {
		t.Fatalf("Catalog() len = %d, want >= 2", len(c1))
	}
	c1[0].ID = "mutated"
	c2 := Catalog()
	if c2[0].ID == "mutated" {
		t.Fatal("Catalog() returned shared slice")
	}
	p1 := Products()
	p1[0].ID = "mutated"
	if Products()[0].ID == "mutated" {
		t.Fatal("Products() returned shared slice")
	}
}
