package selfupdate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyInstallerOffIsIgnoredOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-check.json")
	if err := os.WriteFile(path, []byte("{\"enabled\":false}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if on, found, err := ReadSetting(path); err != nil || found || on {
		t.Fatalf("legacy off = (on %v, found %v, err %v), want ignored (default applies)", on, found, err)
	}
	if err := Write(path, false); err != nil {
		t.Fatal(err)
	}
	if on, found, err := ReadSetting(path); err != nil || !found || on {
		t.Fatalf("user off after 0.1.5 = (on %v, found %v, err %v), want honored", on, found, err)
	}
	if err := os.WriteFile(path, []byte("{\"enabled\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if on, found, err := ReadSetting(path); err != nil || !found || !on {
		t.Fatalf("legacy on = (on %v, found %v, err %v), want on", on, found, err)
	}
}
