// Package brand defines the Webtile brand identity, standalone Webtile Focus product metadata,
// and the unified Webtile product catalog shared with installers and agent setup.
package brand

import (
	"path/filepath"
	"strings"
)

const (
	// BrandName is the human-readable brand display name shown in MCP metadata and CLI headers.
	BrandName = "Webtile"
	// BrandSlug is the canonical lowercase brand directory/namespace slug ("webtile").
	BrandSlug = "webtile"
	// BrandSiteURL is the canonical brand website URL.
	BrandSiteURL = "https://webtile.sh"
	// SiteURL is the canonical Webtile Focus product URL advertised in MCP server metadata.
	SiteURL = "https://webtile.sh/focus/"
	// Tagline is the short description advertised in MCP server metadata and CLI help.
	Tagline = "Single-binary LSP code intelligence and native MCP server."
	// BinaryName is the standalone CLI executable name, used on PATH, in installers, and as the MCP server key.
	BinaryName = "webtile-focus"
	// Repo is the GitHub owner/name repository that publishes releases of the binary.
	Repo = "webtile-oss/focus"
	// DefaultPort is the default loopback TCP port for the shared local daemon.
	DefaultPort = 4243
	// HomebrewTap is the shared Homebrew tap repository under the Webtile organization.
	HomebrewTap = "webtile-oss/tap"
	// ScoopBucketName is the shared Windows Scoop bucket name.
	ScoopBucketName = "webtile-oss"
	// ScoopBucketURL is the shared Windows Scoop bucket repository URL.
	ScoopBucketURL = "https://github.com/webtile-oss/scoop-bucket"
	// UnifiedInstallShURL is the canonical single-command POSIX installer URL for Webtile products.
	UnifiedInstallShURL = "https://webtile.sh/install"
	// UnifiedInstallPs1URL is the canonical single-command PowerShell installer URL for Webtile products.
	UnifiedInstallPs1URL = "https://webtile.sh/install.ps1"
)

// Product describes one shipping or installable tool under the Webtile brand.
type Product struct {
	// ID is the stable lowercase identifier of the product (for example "focus" or "scrape").
	ID string
	// Name is the short product name (for example "Focus").
	Name string
	// Title is the branded display title (for example "Webtile Focus").
	Title string
	// Binary is the standalone CLI executable name (for example "webtile-focus").
	Binary string
	// Repo is the GitHub owner/name repository for the product.
	Repo string
	// SiteURL is the product documentation URL.
	SiteURL string
	// DefaultPort is the default loopback TCP port of the product's shared local daemon.
	DefaultPort int
	// Summary is a concise one-line description of the product.
	Summary string
}

// ProductScrape describes Webtile Scrape in the unified Webtile catalog.
var ProductScrape = Product{
	ID:          "scrape",
	Name:        "Scrape",
	Title:       "Webtile Scrape",
	Binary:      "webtile-scrape",
	Repo:        "webtile-oss/scrape",
	SiteURL:     "https://webtile.sh/scrape/",
	DefaultPort: 4242,
	Summary:     "Single-binary web scraper and native MCP server.",
}

// ProductFocus is the standalone product implemented by this repository.
var ProductFocus = Product{
	ID:          "focus",
	Name:        "Focus",
	Title:       "Webtile Focus",
	Binary:      BinaryName,
	Repo:        Repo,
	SiteURL:     SiteURL,
	DefaultPort: DefaultPort,
	Summary:     Tagline,
}

// ProductSearch describes Webtile Search in the unified Webtile catalog.
var ProductSearch = Product{
	ID:          "search",
	Name:        "Search",
	Title:       "Webtile Search",
	Binary:      "webtile-search",
	Repo:        "webtile-oss/search",
	SiteURL:     "https://webtile.sh/search/",
	DefaultPort: 4244,
	Summary:     "Single-binary web and vertical search engine and native MCP server.",
}

// ProductTrack describes Webtile Track in the unified Webtile catalog.
var ProductTrack = Product{
	ID:          "track",
	Name:        "Track",
	Title:       "Webtile Track",
	Binary:      "webtile-track",
	Repo:        "webtile-oss/track",
	SiteURL:     "https://webtile.sh/track/",
	DefaultPort: 4245,
	Summary:     "Single-binary codebase bug-pattern memory and native MCP server.",
}

// Products returns a fresh copy of the shipping product implemented in this binary.
func Products() []Product {
	return []Product{ProductFocus}
}

// Catalog returns a fresh copy of the full Webtile product catalog used by unified install guidance, in installer order.
func Catalog() []Product {
	return []Product{ProductScrape, ProductFocus, ProductSearch, ProductTrack}
}

// MCPServerName returns the canonical MCP server implementation name and harness registration key ("webtile-focus").
// Using a product-scoped key keeps standalone Webtile tools from overwriting each other in agent harness configs.
func MCPServerName() string {
	return BinaryName
}

// MCPServerTitle returns the human-readable MCP server title for harness UIs ("Webtile Focus").
func MCPServerTitle() string {
	return ProductFocus.Title
}

// ToolTitle returns the branded human-readable display title for an MCP tool action (for example "Webtile Focus Diagnostics").
func ToolTitle(action string) string {
	action = strings.TrimSpace(action)
	if action == "" {
		return ProductFocus.Title
	}
	return ProductFocus.Title + " " + action
}

// EnvPrefix returns the environment variable prefix derived from BinaryName ("WEBTILE_FOCUS_").
func EnvPrefix() string {
	return strings.ReplaceAll(strings.ToUpper(BinaryName), "-", "_") + "_"
}

// ScrubEnvPrefix returns the brand-wide environment variable prefix ("WEBTILE_") scrubbed from child language servers.
func ScrubEnvPrefix() string {
	return strings.ToUpper(BrandSlug) + "_"
}

// EnvVar returns the full environment variable name for suffix under EnvPrefix.
func EnvVar(suffix string) string {
	return EnvPrefix() + suffix
}

// DirPath returns filepath.Join(base, "webtile", "focus", elem...), isolating this tool's runtime, config, and cache
// directories cleanly under the Webtile namespace.
func DirPath(base string, elem ...string) string {
	parts := make([]string, 0, 3+len(elem))
	parts = append(parts, base, BrandSlug, ProductFocus.ID)
	parts = append(parts, elem...)
	return filepath.Join(parts...)
}

// ReleaseTagPathPrefix returns the GitHub path prefix of a release page for Repo ("/webtile-oss/focus/releases/tag/").
func ReleaseTagPathPrefix() string {
	return "/" + Repo + "/releases/tag/"
}

// GoInstallTarget returns the canonical `go install` package target for BinaryName.
func GoInstallTarget() string {
	return "github.com/" + Repo + "/cmd/" + BinaryName + "@latest"
}
