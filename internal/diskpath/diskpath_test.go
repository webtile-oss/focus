package diskpath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// insensitiveLookup behaves like a case-insensitive file system rooted at the real directory tree below root:
// it returns the stored spelling of every component of an existing path, whatever casing it was asked with.
func insensitiveLookup(t *testing.T) func(string) (string, bool) {
	t.Helper()
	return func(p string) (string, bool) {
		vol := filepath.VolumeName(p)
		rest := strings.TrimPrefix(p[len(vol):], string(filepath.Separator))
		cur := vol + string(filepath.Separator)
		if rest == "" {
			return cur, true
		}
		for part := range strings.SplitSeq(rest, string(filepath.Separator)) {
			entries, err := os.ReadDir(cur)
			if err != nil {
				return "", false
			}
			found := ""
			for _, e := range entries {
				if strings.EqualFold(e.Name(), part) {
					found = e.Name()
					break
				}
			}
			if found == "" {
				return "", false
			}
			cur = filepath.Join(cur, found)
		}
		return cur, true
	}
}

func TestTrueCaseWithRestoresStoredSpellingOfExistingComponents(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "myRepo", "pkg", "Sub", "calc.go")
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := insensitiveLookup(t)

	cases := []struct{ name, in, want string }{
		{"upper-cased workspace", filepath.Join(root, "MYREPO"), filepath.Join(root, "myRepo")},
		{"wrongly cased file", filepath.Join(root, "MYREPO", "PKG", "sub", "CALC.GO"), file},
		{"already correct", file, file},
		{"new file keeps its own name in an existing directory", filepath.Join(root, "MYREPO", "pkg", "NewFile.go"), filepath.Join(root, "myRepo", "pkg", "NewFile.go")},
		{"several missing components", filepath.Join(root, "myrepo", "Brand", "New", "x.go"), filepath.Join(root, "myRepo", "Brand", "New", "x.go")},
		{"messy input is cleaned", filepath.Join(root, "MYREPO", "pkg", "..", "pkg", "Sub"), filepath.Join(root, "myRepo", "pkg", "Sub")},
	}
	for _, tc := range cases {
		if got := trueCaseWith(tc.in, lookup); got != tc.want {
			t.Errorf("%s: trueCaseWith(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestTrueCaseWithReturnsCleanedInputWhenNothingExists(t *testing.T) {
	none := func(string) (string, bool) { return "", false }
	in := filepath.Join(string(filepath.Separator), "No", "Such", "..", "Dir")
	want := filepath.Join(string(filepath.Separator), "No", "Dir")
	if got := trueCaseWith(in, none); got != want {
		t.Fatalf("trueCaseWith = %q, want %q", got, want)
	}
}

func TestTrueCaseIsIdentityWhereThePlatformDoesNotNeedIt(t *testing.T) {
	if enabled {
		t.Skip("platform rewrites paths; covered by the darwin test")
	}
	in := filepath.Join(string(filepath.Separator), "Some", "..", "Path")
	if got := TrueCase(in); got != in {
		t.Fatalf("TrueCase(%q) = %q, want it unchanged", in, got)
	}
	if got := TrueCase(""); got != "" {
		t.Fatalf("TrueCase(\"\") = %q", got)
	}
}
