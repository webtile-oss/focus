package harnesscan

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPiMCPAdapterVersionPin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		spec      string
		wantMajor int
		wantOK    bool
	}{
		{"npm:pi-mcp-adapter@3.2.0", 3, true},
		{"npm:pi-mcp-adapter@4.9.1-beta.1", 4, true},
		{"npm:pi-mcp-adapter@^3.2.0", 3, true},
		{"npm:pi-mcp-adapter@~4.0.0", 4, true},
		{"npm:pi-mcp-adapter@v4.1.0", 4, true},
		{"npm:@scope/pi-mcp-adapter@3.2.0", 3, true},
		{"npm:pi-mcp-adapter@5.0.0", 5, true},
		{"npm:pi-mcp-adapter@7.0.1", 7, true},
		{"npm:pi-mcp-adapter@10.0.0", 10, true},
		{"npm:pi-mcp-adapter", 0, false},
		{"npm:pi-mcp-adapter@latest", 0, false},
		{"git:github.com/example/pi-mcp-adapter@3a9f12c", 0, false},
		{"npm:other-package@3.0.0", 0, false},
	}
	for _, tc := range tests {
		gotMajor, gotOK := piMCPAdapterVersionPin(tc.spec)
		if gotMajor != tc.wantMajor || gotOK != tc.wantOK {
			t.Errorf("piMCPAdapterVersionPin(%q) = (%d, %v), want (%d, %v)", tc.spec, gotMajor, gotOK, tc.wantMajor, tc.wantOK)
		}
	}
}

func TestScanPiMCPAdapterMatrix(t *testing.T) {
	t.Parallel()
	piDir := func(b *box) string { return filepath.Join(b.home, ".pi", "agent") }

	t.Run("adapter >= 5.0 suppresses false warning for direct and deferred exposure", func(t *testing.T) {
		for _, exposure := range []string{"direct", "deferred", "hidden"} {
			t.Run(exposure, func(t *testing.T) {
				b := newBox(t)
				exe := b.exe(filepath.Join(b.bin, "webtile-test"))
				b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON(exe, `"exposure":"`+exposure+`"`))
				b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)

				h := harnessOf(t, b.scan(), "pi")
				if !h.PiMCPAdapterInstalled {
					t.Fatal("PiMCPAdapterInstalled = false, want true")
				}
				if h.HasFinding(CodeShadowedByPiMCPAdapter) {
					t.Fatalf("unexpected %s finding for exposure=%q on >= 5.0: %+v", CodeShadowedByPiMCPAdapter, exposure, h.Findings)
				}
			})
		}
	})

	t.Run("adapter >= 5.0 with empty or codemode exposure warns accurately without claiming mcp.json is unread", func(t *testing.T) {
		for _, extra := range []string{"", `"exposure":"codemode"`} {
			b := newBox(t)
			exe := b.exe(filepath.Join(b.bin, "webtile-test"))
			b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON(exe, extra))
			b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)

			h := harnessOf(t, b.scan(), "pi")
			if !h.PiMCPAdapterInstalled {
				t.Fatal("PiMCPAdapterInstalled = false, want true")
			}
			var found *Finding
			for i := range h.Findings {
				if h.Findings[i].Code == CodeShadowedByPiMCPAdapter {
					found = &h.Findings[i]
				}
			}
			if found == nil {
				t.Fatalf("expected %s finding for extra=%q, got %+v", CodeShadowedByPiMCPAdapter, extra, h.Findings)
			}
			if found.Severity != SeverityWarn {
				t.Errorf("severity = %q, want %q", found.Severity, SeverityWarn)
			}
			if strings.Contains(found.Message, "invisible") || strings.Contains(found.Message, "and not ") {
				t.Errorf("message falsely claims mcp.json is unread on >= 5.0: %q", found.Message)
			}
			if !strings.Contains(found.Message, "proxy-only") || !strings.Contains(found.Message, "--pi-exposure") {
				t.Errorf("message missing proxy-only / --pi-exposure guidance: %q", found.Message)
			}
		}
	})

	t.Run("PI_MCP_CONFIG_MODE=exclusive emits SeverityWarn even with direct exposure on >= 5.0", func(t *testing.T) {
		b := newBox(t)
		exe := b.exe(filepath.Join(b.bin, "webtile-test"))
		b.vars["PI_MCP_CONFIG_MODE"] = "exclusive"
		b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON(exe, `"exposure":"direct"`))
		b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)

		h := harnessOf(t, b.scan(), "pi")
		if !h.PiMCPAdapterInstalled {
			t.Fatal("PiMCPAdapterInstalled = false, want true")
		}
		var found *Finding
		for i := range h.Findings {
			if h.Findings[i].Code == CodeShadowedByPiMCPAdapter {
				found = &h.Findings[i]
			}
		}
		if found == nil || found.Severity != SeverityWarn {
			t.Fatalf("expected SeverityWarn %s for exclusive mode, got %+v", CodeShadowedByPiMCPAdapter, h.Findings)
		}
		if !strings.Contains(found.Message, "PI_MCP_CONFIG_MODE=exclusive") {
			t.Errorf("message missing exclusive mode explanation: %q", found.Message)
		}
	})

	t.Run("explicit < 5.0 version pin emits SeverityWarn even with direct exposure", func(t *testing.T) {
		b := newBox(t)
		exe := b.exe(filepath.Join(b.bin, "webtile-test"))
		b.write(filepath.Join(piDir(b), "mcp.json"), mcpJSON(exe, `"exposure":"direct"`))
		b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:pi-mcp-adapter@3.2.0"]}`)

		h := harnessOf(t, b.scan(), "pi")
		if !h.PiMCPAdapterInstalled {
			t.Fatal("PiMCPAdapterInstalled = false, want true")
		}
		var found *Finding
		for i := range h.Findings {
			if h.Findings[i].Code == CodeShadowedByPiMCPAdapter {
				found = &h.Findings[i]
			}
		}
		if found == nil || found.Severity != SeverityWarn {
			t.Fatalf("expected SeverityWarn %s for < 5.0 pin, got %+v", CodeShadowedByPiMCPAdapter, h.Findings)
		}
		if !strings.Contains(found.Message, "older than 5.0") {
			t.Errorf("message missing < 5.0 explanation: %q", found.Message)
		}
	})

	t.Run("adapter >= 5.0 with no mcp.json entry emits SeverityInfo and sets PiMCPAdapterInstalled", func(t *testing.T) {
		b := newBox(t)
		b.write(filepath.Join(piDir(b), "settings.json"), `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)

		h := harnessOf(t, b.scan(), "pi")
		if !h.PiMCPAdapterInstalled {
			t.Fatal("PiMCPAdapterInstalled = false, want true")
		}
		var found *Finding
		for i := range h.Findings {
			if h.Findings[i].Code == CodeShadowedByPiMCPAdapter {
				found = &h.Findings[i]
			}
		}
		if found == nil || found.Severity != SeverityInfo {
			t.Fatalf("expected SeverityInfo %s when server not yet in mcp.json, got %+v", CodeShadowedByPiMCPAdapter, h.Findings)
		}
	})

	t.Run("without pi-mcp-adapter or when excluded with leading dash PiMCPAdapterInstalled is false", func(t *testing.T) {
		for _, settingsJSON := range []string{`{"packages":["npm:other@1.0.0"]}`, `{"extensions":["-pi-mcp-adapter"]}`} {
			b := newBox(t)
			b.write(filepath.Join(piDir(b), "settings.json"), settingsJSON)

			h := harnessOf(t, b.scan(), "pi")
			if h.PiMCPAdapterInstalled {
				t.Errorf("settings %s: PiMCPAdapterInstalled = true, want false", settingsJSON)
			}
			if h.HasFinding(CodeShadowedByPiMCPAdapter) {
				t.Errorf("settings %s: unexpected %s finding", settingsJSON, CodeShadowedByPiMCPAdapter)
			}
		}
	})
}
