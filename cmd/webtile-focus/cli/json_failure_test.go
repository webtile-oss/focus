package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/webtile-oss/focus/internal/brand"
)

// decodeOneJSONFailure decodes out as exactly one jsonFailure object with nothing after it.
func decodeOneJSONFailure(t *testing.T, out string) jsonFailure {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(out))
	var got jsonFailure
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("stdout is not a JSON failure object: %v\nstdout: %q", err, out)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout has data after the failure object (%v): %q", err, out)
	}
	return got
}

func TestJSONUsageErrorWritesOneFailureObjectOnStdout(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := runSymbols([]string{"--json", "--file", "a.go", "--query", "x"}, &stdout, &stderr)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d", code, exitUsage)
	}
	want := "symbols requires exactly one of --file or --query"
	if got := decodeOneJSONFailure(t, stdout.String()); got.Success || got.Code != "INVALID_REQUEST" || got.Error != want {
		t.Fatalf("failure object = %+v, want success false, code INVALID_REQUEST, error %q", got, want)
	}
	if got, wantErr := stderr.String(), brand.BinaryName+": "+want+"\n"; got != wantErr {
		t.Fatalf("stderr = %q, want %q", got, wantErr)
	}
}

func TestJSONRuntimeErrorWritesFailureObjectOnStdout(t *testing.T) {
	t.Parallel()

	// A directory where the trust store file should be makes reading the store fail at runtime.
	var stdout, stderr bytes.Buffer
	code := executeTrust([]string{"--list", "--json", "--" + flagTrustFile, t.TempDir()}, func(string) string { return "" }, &stdout, &stderr)
	if code != exitFailure {
		t.Fatalf("exit code = %d, want %d; stderr %q", code, exitFailure, stderr.String())
	}
	got := decodeOneJSONFailure(t, stdout.String())
	if got.Success || got.Code != "INTERNAL_ERROR" || got.Error == "" {
		t.Fatalf("failure object = %+v, want success false, code INTERNAL_ERROR and a message", got)
	}
	if !strings.HasPrefix(stderr.String(), brand.BinaryName+": ") {
		t.Fatalf("stderr = %q, want the existing %q line", stderr.String(), brand.BinaryName+": ...")
	}
}

func TestNoJSONFlagKeepsStdoutEmptyOnFailure(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	if code := runSymbols([]string{"--file", "a.go", "--query", "x"}, &stdout, &stderr); code != exitUsage {
		t.Fatalf("exit code = %d, want %d", code, exitUsage)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout without --json = %q, want empty", stdout.String())
	}
}
