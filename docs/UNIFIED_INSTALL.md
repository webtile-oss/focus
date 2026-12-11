# Unified Webtile Installer Specification

All Webtile products share one install entrypoint so users and coding agents never need to memorize separate installer URLs per tool:

- **macOS and Linux:** `curl -fsSL https://webtile.sh/install | sh` (source: [`scripts/webtile-install.sh`](../scripts/webtile-install.sh))
- **Windows (PowerShell 5.1 and 7):** `irm https://webtile.sh/install.ps1 | iex` (source: [`scripts/webtile-install.ps1`](../scripts/webtile-install.ps1))

Each repository also keeps its own standalone installer (`scripts/install.sh` and `scripts/install.ps1`) for pinned or single-product workflows.

---

## 1. Human Interactive Flow

When a person runs the installer in a terminal without `--products` (`-Products`):

```sh
curl -fsSL https://webtile.sh/install | sh
```

```powershell
irm https://webtile.sh/install.ps1 | iex
```

1. The installer reads from the controlling terminal (`/dev/tty` on POSIX, interactive console on Windows) and displays the numbered product catalog plus an `all` option.
2. The user selects one or more products by number (`1,2`), product ID (`focus`, `scrape,focus`), or `all`.
3. Each selected release archive is downloaded over HTTPS and verified against its unique SHA-256 entry in `checksums.txt` before extraction.
4. `PATH` is updated at most once after all selected binaries are installed into `INSTALL_DIR` (`~/.local/bin` on POSIX, `%LOCALAPPDATA%\Programs\webtile` on Windows).
5. The installer runs `<binary> setup` for each installed product so every product registers its MCP server and agent skill cleanly.

---

## 2. Agent and CI Non-Interactive Flow

Coding agents and scripts run without a controlling terminal. The unified installer **never guesses silently** when `--products` is omitted in a non-interactive run: it prints the product catalog plus exact non-interactive commands, changes nothing, and exits `0`.

### Discover available products

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --list
```

```powershell
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -List
```

### Install non-interactively

macOS and Linux:

```sh
curl -fsSL https://webtile.sh/install | sh -s -- --products focus --yes
curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,focus --yes --harness claude,codex
curl -fsSL https://webtile.sh/install | sh -s -- --products all --yes --add-to-path
```

Windows PowerShell:

```powershell
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products focus -Yes
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products scrape,focus -Yes -Harness claude,codex
& ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products all -Yes
```

Environment variables (`PRODUCTS`, `YES`, `HARNESS`, `NO_SETUP`, `INSTALL_DIR`, `VERSION`, `VERSION_<ID>`, `ALLOW_ROOT`, `FORCE`) are also accepted when piping directly into `iex` or `sh`.

### Flags reference (POSIX `webtile-install.sh`)

| Flag | Effect |
| --- | --- |
| `--list` | Prints `id`, `binary`, `repo`, and `summary` for every catalog product and exits `0`. |
| `--products <csv\|all>` | Selects products to install (`focus`, `scrape,focus`, `all`). Repeatable; deduplicated in order. Rejects unknown IDs before downloading anything. |
| `--no-setup` | Installs binaries only; skips `<binary> setup`. Same as `NO_SETUP=1`. |
| `--add-to-path` | Appends `INSTALL_DIR` to the login shell profile once without prompting. |
| `--no-modify-path` | Never edits a shell profile; prints the PATH line instead. |
| Other flags | Forwarded intact to each installed product's `<binary> setup` (for example `--yes`, `--harness claude`, `--dry-run`, `--allow-root`). |

---

## 3. Product Catalog Schema

The unified installers are driven by a single declarative catalog block at the top of each script, matching `brand.Catalog()` in `internal/brand/brand.go`.

In [`scripts/webtile-install.sh`](../scripts/webtile-install.sh):

```sh
# Product catalog: id|binary|repo|summary
WEBTILE_CATALOG='
scrape|webtile-scrape|webtile-oss/scrape|Single-binary web scraper and native MCP server.
focus|webtile-focus|webtile-oss/focus|Single-binary LSP code intelligence and native MCP server.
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
    }
)
```

---

## 4. Adding a New Webtile Product

Adding a third or fourth Webtile tool (for example `search` / `webtile-search`) requires:

1. **One catalog row** in `scripts/webtile-install.sh`, `scripts/webtile-install.ps1`, and `internal/brand/brand.go` (`brand.Catalog()`):
   - `id`: short lowercase identifier (`search`)
   - `binary`: executable name (`webtile-search`)
   - `repo`: GitHub release repository (`webtile-oss/search`)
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

- **HTTPS-only downloads:** Enforced with `curl --proto '=https' --proto-redir '=https'` (or `https://` scheme validation for `wget` and PowerShell) unless `BASE_URL` or `BASE_URL_<ID>` is explicitly set.
- **Unique SHA-256 verification:** Every archive must match exactly one line in `checksums.txt` before extraction.
- **Safe overwrite guards:** Refuses running as root/Administrator unless `ALLOW_ROOT=1`; refuses overwriting directories, package-manager paths (`/usr/bin`, Homebrew, Nix, Snap, `go/bin`, Scoop), symlinks, files owned by another UID, or files lacking the `github.com/<repo>` marker unless `FORCE=1`.
- **Atomic replacement:** Stages each binary as `.<binary>.tmp.<pid>` (or moves running Windows `.exe` to `.old`) before moving into place.
- **Offline test overrides:** `BASE_URL` supports both per-product directories (`<BASE_URL>/<id>/checksums.txt` and `<BASE_URL>/<id>/<asset>`) and flat directories (`<BASE_URL>/checksums.txt` and `<BASE_URL>/<asset>`), plus `VERSION` and `VERSION_<ID>` overrides. Run the full offline suite with:

```sh
TMPDIR=/path/to/scratch sh scripts/install_test.sh
```
