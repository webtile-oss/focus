package ferr

import (
	"errors"
	"fmt"
	"testing"
)

func TestErrorAndCodeOf(t *testing.T) {
	base := errors.New("boom")
	e := Wrap(CodeTimeout, "wait exceeded", base)
	if e.Error() != "TIMEOUT: wait exceeded: boom" {
		t.Fatalf("Error() = %q", e.Error())
	}
	if !errors.Is(e, base) {
		t.Fatal("errors.Is failed on wrapped cause")
	}
	wrapped := fmt.Errorf("outer: %w", e)
	code, ok := CodeOf(wrapped)
	if !ok || code != CodeTimeout {
		t.Fatalf("CodeOf() = (%q, %v), want (%q, true)", code, ok, CodeTimeout)
	}
	if _, ok := CodeOf(base); ok {
		t.Fatal("CodeOf returned ok for plain error")
	}
	plain := New(CodeNotFound, "missing file")
	if plain.Error() != "NOT_FOUND: missing file" {
		t.Fatalf("New().Error() = %q", plain.Error())
	}
}
