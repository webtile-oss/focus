package selfupdate

import (
	"errors"
	"fmt"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
)

// ErrManagedInstall is returned by Client.Apply when the running executable belongs to a package
// manager and Client.Force is false.
var ErrManagedInstall = errors.New("executable is managed by a package manager")

// Managed reports the package manager that owns the executable at exePath and the command or
// instruction that upgrades it. It returns empty strings for a standalone install, such as
// /usr/local/bin or a home directory.
//
// The rules match path text only, so goos does not change the result. It is part of the signature
// that callers build against.
func Managed(exePath, _ string) (manager, hint string) {
	lower := strings.ToLower(exePath)
	bin := brand.BinaryName
	switch {
	case strings.Contains(exePath, "/Cellar/"), strings.Contains(exePath, "/Caskroom/"),
		strings.Contains(exePath, "/homebrew/"), strings.Contains(exePath, "/linuxbrew/"):
		return "homebrew", "brew upgrade " + bin
	case strings.Contains(lower, `\scoop\`), strings.Contains(lower, "/scoop/"):
		return "scoop", "scoop update " + bin
	case strings.HasPrefix(exePath, "/usr/bin/"), strings.HasPrefix(exePath, "/bin/"),
		strings.HasPrefix(exePath, "/usr/sbin/"), strings.HasPrefix(exePath, "/usr/lib/"):
		return "system package manager", fmt.Sprintf("update it with your system package manager (dnf upgrade %s / apt install --only-upgrade %s / apk upgrade %s)", bin, bin, bin)
	case strings.Contains(exePath, "/nix/store/"):
		return "nix", "update it through nix"
	case strings.Contains(exePath, "/snap/"):
		return "snap", "snap refresh " + bin
	case strings.Contains(exePath, "/go/bin/"), strings.Contains(lower, `\go\bin\`):
		return "go install", "go install " + brand.GoInstallTarget()
	}
	return "", ""
}
