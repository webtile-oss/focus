//go:build darwin

package delta

import (
	"testing"

	"github.com/webtile-oss/focus/internal/engine"
)

func TestDiffTreatsCaseVariantsOfAFileAsTheSameFileOnMacOS(t *testing.T) {
	before := []engine.Diagnostic{{File: "src/main.c", Line: 2, Column: 1, Severity: "error", Code: "undeclared", Message: "use of undeclared identifier 'x'"}}
	after := []engine.Diagnostic{{File: "src/Main.c", Line: 2, Column: 1, Severity: "error", Code: "undeclared", Message: "use of undeclared identifier 'x'"}}
	text := "int main(void) {\n  return x;\n}\n"
	res := Diff(before, after, map[string]string{"src/main.c": text}, map[string]string{"src/Main.c": text})
	if len(res.New) != 0 || res.FilteredPreExisting != 1 {
		t.Fatalf("Diff = %+v, want the pre-existing error filtered despite the case difference", res)
	}
}
