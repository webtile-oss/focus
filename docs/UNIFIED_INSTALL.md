# Unified Webtile Installer Specification

All Webtile products share one install entrypoint so users and coding agents never need to memorize separate installer URLs per tool:

- **macOS and Linux:** `curl -fsSL https://webtile.sh/install | sh` (source: [`scripts/webtile-install.sh`](../scripts/webtile-install.sh))
- **Windows (PowerShell 5.1 and 7):** `irm https://webtile.sh/install.ps1 | iex` (source: [`scripts/webtile-install.ps1`](../scripts/webtile-install.ps1))

`scripts/webtile-install.sh` and `scripts/webtile-install.ps1` are byte-identical copies of the canonical installers in the `webtile-oss/track` repository (`scripts/webtile-install.sh`, `scripts/webtile-install.ps1`). Change them there and copy them here; do not edit these copies in place.

Each repository also keeps its own standalone installer (`scripts/install.sh` and `scripts/install.ps1`) for pinned or single-product workflows. The standalone `webtile-focus` installers are the only installers this repository owns.

---

## 1. Human Interactive Flow

When a person runs the installer in a terminal without `--products` (`-Products`):

```sh
curl -fsSL https://webtile.sh/install | sh
```

```powershell
irm https://webtile.sh/install.ps1 | iex
```

1. The installer reads from the controlling terminal (`/dev/tty` on POSIX, interactive console on Windows) and displays the numbered product catalog (`scrape`, `focus`, `search`, `track`) plus an `all` option.
2. The user selects one or more products by number (`1,2`), product ID (`focus`, `scrape,focus`), or `all`.
3. Each selected release archive is downloaded over HTTPS and verified against its unique SHA-256 entry in `checksums.txt` before extraction.
4. `PATH` is updated at most once after all selected binaries are installed into `INSTALL_DIR` (`~/.local/bin` on POSIX, `%LOCALAPPDATA%\Programs\webtile` on Windows).
5. Across the installed products, the installer first runs `<binary> setup --dry-run` for each binary and shows one combined preview. It then asks once to apply setup (`[Y/n]`), once about silent agent hooks when a selected product supports `--hooks` (`[y/N]`). It then runs `<binary> setup --yes` (adding `--update-check=<on|off>` only when it was given) and `--hooks=<on|off>` only for products whose `setup --help` advertises `--hooks`.

---

## 2. Agent and CI Non-Interactive Flow

Coding agents and scripts run without a controlling terminal. The unified installer **never guesses silently** when `--products` is omitted in a non-interactive run: it prints the product catalog plus exact non-interactive commands, changes nothing, and exits `0`. The bare commands above therefore install nothing when no terminal is attached; scripts and agents pass the product list explicitly.

Discover the catalog:

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --list
```

```powershell
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -List
```

Install `webtile-focus` non-interactively (macOS and Linux, then Windows PowerShell):

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --products focus --yes
```

```powershell
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products focus -Yes
```

Other non-interactive forms:

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,focus --yes --harness claude,codex
curl -fsSL https://webtile.sh/install | sh -s -- --all --yes --add-to-path
curl -fsSL https://webtile.sh/install | sh -s -- --uninstall focus --yes
```

```powershell
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products scrape,focus -Yes -Harness claude,codex
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -All -Yes
```

Environment variables (`PRODUCTS`, `NO_SETUP`, `INSTALL_DIR`, `VERSION`, `VERSION_<ID>`, `BASE_URL`, `BASE_URL_<ID>`, `ALLOW_ROOT`, `FORCE`) are also accepted when piping directly into `sh` or `iex`.

### Flags reference (POSIX `webtile-install.sh`)

| Flag | Effect |
| --- | --- |
| `--list` | Prints `id`, `binary`, `repo`, and `summary` for every catalog product and exits `0`. |
| `--products <csv\|all>` | Selects products to install (`focus`, `scrape,focus`, `all`). Rejects unknown IDs before downloading anything. |
| `--all` | Shortcut for `--products all`. |
| `--uninstall <csv\|all>` | Runs `<binary> setup --undo --yes`, removes only binaries that carry the module marker in `INSTALL_DIR`, and removes the profile `PATH` line only when no other Webtile binary remains. |
| `--dir <path>` | Destination directory for all binaries (overrides `INSTALL_DIR`; default `~/.local/bin`). |
| `--no-setup` | Installs binaries only; skips `<binary> setup`. Same as `NO_SETUP=1`. |
| `--dry-run` | Previews the install, uninstall, or setup plan without changing files. |
| `--yes` | Applies setup or uninstall without prompting. |
| `--add-to-path` / `--no-modify-path` | Appends `INSTALL_DIR` to the login shell profile once, or prints the PATH line instead. |
| `--harness <csv>` | Limits setup to the named agent harnesses. Forwarded to each `<binary> setup`. |
| `--hooks <on\|off>` | Forwards `--hooks=<on\|off>` only to products whose `setup --help` advertises `--hooks`; other products are skipped. |
| `--update-check <on\|off>` | Sets the daily release check, which is on by default and only notifies (the agent offers an update; nothing is installed without the user's consent). Forwarded to each `<binary> setup`; without it the installer writes no setting. |
| `--allow-root` | Allows install, setup, and uninstall as root. Also requires `ALLOW_ROOT=1`. |

PowerShell (`webtile-install.ps1`) accepts `-List`, `-Products`, `-All`, `-Uninstall`, `-Dir`, `-NoSetup`, `-Yes`, `-Harness`, `-Hooks`, `-UpdateCheck`, `-DryRun`, `-AllowRoot`, and `-NoModifyPath`, plus `-InstallDir`, `-BaseUrl`, `-Version`, and `-Force`. It has no `-AddToPath` switch.

---

## 3. Product Catalog Schema

The unified installers are driven by a single declarative catalog block at the top of each script, matching the canonical [`catalog.json`](https://github.com/webtile-oss/track/blob/main/catalog.json) in `webtile-oss/track` and `brand.Catalog()` in `internal/brand/brand.go`, in installer order:

In [`scripts/webtile-install.sh`](../scripts/webtile-install.sh):

```sh
# Product catalog: id|binary|repo|summary
WEBTILE_CATALOG='
scrape|webtile-scrape|webtile-oss/scrape|Single-binary web scraper and native MCP server.
focus|webtile-focus|webtile-oss/focus|Single-binary LSP code intelligence and native MCP server.
search|webtile-search|webtile-oss/search|Single-binary web and vertical search engine and native MCP server.
track|webtile-track|webtile-oss/track|Single-binary codebase bug-pattern memory and native MCP server.
'
```

In [`scripts/webtile-install.ps1`](../scripts/webtile-install.ps1):

```powershell
$WebtileCatalog = @(
    [pscustomobject]@{
        Id      = 'scrape'
        Binary  = 'webtile-scrape'
        Repo    = 'webtile-oss/scrape'
        Summary = 'Single-binary web scraper and native MCP server.'
    },
    [pscustomobject]@{
        Id      = 'focus'
        Binary  = 'webtile-focus'
        Repo    = 'webtile-oss/focus'
        Summary = 'Single-binary LSP code intelligence and native MCP server.'
    },
    [pscustomobject]@{
        Id      = 'search'
        Binary  = 'webtile-search'
        Repo    = 'webtile-oss/search'
        Summary = 'Single-binary web and vertical search engine and native MCP server.'
    },
    [pscustomobject]@{
        Id      = 'track'
        Binary  = 'webtile-track'
        Repo    = 'webtile-oss/track'
        Summary = 'Single-binary codebase bug-pattern memory and native MCP server.'
    }
)
```

---

## 4. Adding a New Webtile Product

Adding a fifth Webtile tool (for example `webtile-foo`) requires:

1. **One catalog row** in `catalog.json` in `webtile-oss/track` and in the canonical `webtile-oss/track` copies of `scripts/webtile-install.sh` and `scripts/webtile-install.ps1`, then the byte-identical copies in every product repository, plus one `Product` value in `internal/brand/brand.go` (`brand.Catalog()`):
   - `id`: short lowercase identifier (`foo`)
   - `binary`: executable name (`webtile-foo`)
   - `repo`: GitHub release repository (`webtile-oss/foo`)
   - `summary`: plain one-line description
2. **Standard release archives** published on GitHub Releases:
   - POSIX tarballs: `<binary>_<version>_<os>_<arch>.tar.gz` (`linux`/`darwin`, `amd64`/`arm64`) containing `<binary>` at archive root
   - Windows archive: `<binary>_<version>_windows_amd64.zip` containing `<binary>.exe` at archive root
   - Checksums file: `checksums.txt` containing one `<sha256>  <asset>` line per archive
   - Embedded Go module path `github.com/<repo>` in the binary (used for overwrite ownership verification)
3. **Standard `<binary> setup` contract:**
   - Supports `--yes`, `--harness <csv>`, `--dry-run`, `--undo`, `--allow-root`, and `--update-check=<on|off>`.
   - Registers its MCP server under the **product-scoped key equal to `<binary>`** (for example `webtile-scrape`, `webtile-focus`, `webtile-search`) so installing multiple Webtile tools never overwrites another product's MCP entry.
   - Installs its managed agent skill into `<skillsDir>/<binary>/SKILL.md` with a product-specific managed marker comment.
   - Isolates all config, cache, and runtime state under `<base>/webtile/<id>/` (via `brand.DirPath`).
   - Namespaces environment variables as `WEBTILE_<UPPER_ID>_*` and scrubs `WEBTILE_*` from child processes.

---

## 5. Security and Offline Testing

- **HTTPS-only downloads:** Enforced with `curl --proto '=https' --proto-redir '=https'`, and with an `https://` scheme check on the `wget` fallback, unless `BASE_URL` or `BASE_URL_<ID>` is explicitly set.
- **Unique SHA-256 verification:** Every archive must match exactly one line in `checksums.txt` before extraction.
- **Safe overwrite guards:** Refuses running as root/Administrator unless `ALLOW_ROOT=1`; refuses overwriting directories, package-manager paths (POSIX: `/usr/bin`, `/bin`, `/usr/sbin`, `/usr/lib`, Homebrew Cellar and Caskroom, Nix store, Snap, `go/bin`; Windows: paths under a `scoop\` directory), symlinks, files owned by another UID, or files lacking the `github.com/<repo>` marker unless `FORCE=1`.
- **Atomic replacement:** Stages each binary as `.<binary>.tmp.<pid>` (or moves running Windows `.exe` to `.old`) before moving into place.
- **Offline test overrides:** `BASE_URL` supports both per-product directories (`<BASE_URL>/<id>/checksums.txt` and `<BASE_URL>/<id>/<asset>`) and flat directories (`<BASE_URL>/checksums.txt` and `<BASE_URL>/<asset>`), plus `VERSION` and `VERSION_<ID>` overrides. Run the full offline suite with:

```sh
TMPDIR=/path/to/scratch sh scripts/install_test.sh
```

The suite needs `curl` and `python3`: `python3 -m http.server` serves the stub release fixtures on `127.0.0.1`, and `python3` also flips one byte of a fixture archive for the tamper case. It creates its files only under `TMPDIR` and runs detached from any terminal.
