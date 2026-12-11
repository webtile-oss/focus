package agentskill

import (
	"bytes"
	"strings"
	"testing"
)

func TestRenderAndManaged(t *testing.T) {
	def := Render("webtile-focus")
	if !Managed(def) {
		t.Fatal("default rendered SKILL.md should be Managed")
	}
	if strings.Contains(string(def), "On this machine, run it as") {
		t.Fatal("default command should not add absolute-path note")
	}
	custom := Render("/opt/bin/webtile-focus")
	if !Managed(custom) {
		t.Fatal("custom rendered SKILL.md should be Managed")
	}
	if !bytes.Contains(custom, []byte("`/opt/bin/webtile-focus`")) {
		t.Fatalf("custom path note missing from %q", string(custom))
	}
	if Managed([]byte("# User custom skill\n")) {
		t.Fatal("unmarked file should not be Managed")
	}
}
