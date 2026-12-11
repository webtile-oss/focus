# Unified installer for Webtile products on Windows (https://webtile.sh/install.ps1).
#
# Installs one or more Webtile binaries from GitHub releases, verifies each SHA-256 checksum against checksums.txt,
# updates the user PATH once when needed, and runs "<binary> setup" for each installed product.
#
# Usage, in Windows PowerShell 5.1 or PowerShell 7:
#   irm https://webtile.sh/install.ps1 | iex
#   & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -List
#   & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products focus -Yes
#   & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products scrape,focus -Yes -Harness claude
#   & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products all -Yes
#
# Or with environment variables before "irm ... | iex":
#   $env:PRODUCTS = 'focus'; $env:YES = '1'; irm https://webtile.sh/install.ps1 | iex
#
# Environment overrides:
#   PRODUCTS        Comma-separated product IDs (for example focus or scrape,focus) or "all".
#   VERSION         Release version override for all selected products (with or without leading v).
#   VERSION_<ID>    Per-product version override (for example VERSION_FOCUS, VERSION_SCRAPE).
#   INSTALL_DIR     Destination folder for all binaries. Default: $env:LOCALAPPDATA\Programs\webtile.
#   BASE_URL        Override base URL for offline tests or mirrors. Supports both per-product layout
#                   (<BASE_URL>/<id>/checksums.txt and <BASE_URL>/<id>/<asset>) and flat layout
#                   (<BASE_URL>/checksums.txt and <BASE_URL>/<asset>).
#   BASE_URL_<ID>   Per-product base URL override (for example BASE_URL_FOCUS).
#   NO_SETUP        Set to 1 to skip "<binary> setup".
#   ALLOW_ROOT      Set to 1 to allow a run as Administrator. Default: refused.
#   FORCE           Set to 1 to replace a binary owned by Scoop.
#   YES             Set to 1 to forward --yes to "<binary> setup".
#   HARNESS         Agent harness filter forwarded as --harness <value> to "<binary> setup".
#
# Windows ARM64 has no arm64 release archive yet, so it installs the amd64 build, which runs under emulation.
param(
    [switch]$List,
    [string]$Products = '',
    [switch]$NoSetup,
    [switch]$Yes,
    [string]$Harness = '',
    [switch]$DryRun,
    [switch]$AllowRoot,
    [switch]$NoModifyPath,
    [string]$InstallDir = '',
    [string]$BaseUrl = '',
    [string]$Version = '',
    [switch]$Force,
    [switch]$Help
)

& {
    param($Opts)

    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'

    # -----------------------------------------------------------------------
    # Product catalog: to add a new Webtile product (for example search),
    # append one object to $WebtileCatalog below.
    # -----------------------------------------------------------------------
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

    function Show-WebtileUsage {
        Write-Output 'Usage: webtile-install.ps1 [-List] [-Products <csv|all>] [-NoSetup] [-Yes] [-Harness <csv>] [-DryRun] [-AllowRoot] [-NoModifyPath]'
        Write-Output ''
        Write-Output 'Examples:'
        Write-Output '  irm https://webtile.sh/install.ps1 | iex'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -List'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products focus -Yes'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products scrape,focus -Yes'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products all -Yes'
    }

    function Show-WebtileCatalog {
        Write-Output 'Available Webtile products:'
        foreach ($item in $WebtileCatalog) {
            Write-Output ('  {0,-8} {1,-16} {2,-22} {3}' -f $item.Id, $item.Binary, $item.Repo, $item.Summary)
        }
    }

    function Get-CatalogProduct([string]$Id) {
        foreach ($item in $WebtileCatalog) {
            if ($item.Id -eq $Id) { return $item }
        }
        return $null
    }

    function Resolve-SelectedProducts([string]$Raw, [bool]$AllowNumbers) {
        $selected = @()
        $seen = @{}
        $tokens = @($Raw -split '[,\s]+' | Where-Object { $_ -ne '' })
        foreach ($tok in $tokens) {
            $norm = $tok.Trim().ToLowerInvariant()
            if ($norm -eq 'all' -or ($AllowNumbers -and $norm -eq 'a')) {
                foreach ($item in $WebtileCatalog) {
                    if (-not $seen.ContainsKey($item.Id)) {
                        $seen[$item.Id] = $true
                        $selected += $item
                    }
                }
                continue
            }
            $item = $null
            if ($AllowNumbers -and $norm -match '^\d+$') {
                $idx = [int]$norm
                if ($idx -lt 1 -or $idx -gt $WebtileCatalog.Count) {
                    throw "unknown product number: $tok"
                }
                $item = $WebtileCatalog[$idx - 1]
            }
            else {
                $item = Get-CatalogProduct $norm
                if ($null -eq $item) {
                    $validIds = ($WebtileCatalog | ForEach-Object { $_.Id }) -join ', '
                    throw "unknown product: $tok (valid products: $validIds, all; run with -List to inspect)"
                }
            }
            if (-not $seen.ContainsKey($item.Id)) {
                $seen[$item.Id] = $true
                $selected += $item
            }
        }
        if ($selected.Count -eq 0) {
            throw 'no products selected; specify -Products <list|all> or run with -List'
        }
        return ,$selected
    }

    function Test-WebtileInteractive {
        if (-not [Environment]::UserInteractive) { return $false }
        try {
            if ([Console]::IsInputRedirected) { return $false }
        }
        catch {
            return $false
        }
        return $true
    }

    function Show-NonInteractiveGuidance {
        Write-Output 'No products selected and no interactive terminal available to prompt. Nothing was installed.'
        Write-Output ''
        Show-WebtileCatalog
        Write-Output ''
        Write-Output 'Re-run with -Products <list|all> (or set $env:PRODUCTS):'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -List'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products focus -Yes'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products scrape,focus -Yes'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products all -Yes'
    }

    function Get-WebtileArch {
        $raw = $env:PROCESSOR_ARCHITEW6432
        if ([string]::IsNullOrEmpty($raw)) { $raw = $env:PROCESSOR_ARCHITECTURE }
        if ([string]::IsNullOrEmpty($raw)) { $raw = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() }
        switch ($raw.ToUpperInvariant()) {
            'AMD64' { return 'amd64' }
            'X64' { return 'amd64' }
            'ARM64' { return 'arm64' }
            default { throw "unsupported architecture: $raw" }
        }
    }

    function Test-WebtileElevated {
        if ([System.Environment]::OSVersion.Platform -ne [System.PlatformID]::Win32NT) { return $false }
        $identity = [System.Security.Principal.WindowsIdentity]::GetCurrent()
        $principal = New-Object System.Security.Principal.WindowsPrincipal($identity)
        return $principal.IsInRole([System.Security.Principal.WindowsBuiltInRole]::Administrator)
    }

    function Get-WebtileFile([string]$Url, [string]$Path, [bool]$HttpsOnly) {
        if ($HttpsOnly -and -not $Url.StartsWith('https://', [System.StringComparison]::OrdinalIgnoreCase)) {
            throw "refusing non-HTTPS URL: $Url"
        }
        try {
            Invoke-WebRequest -UseBasicParsing -Uri $Url -OutFile $Path
        }
        catch {
            throw "download failed: $Url ($($_.Exception.Message))"
        }
    }

    function Get-ProductVersion($Product, [string]$GlobalVersion) {
        $upperId = $Product.Id.ToUpperInvariant().Replace('-', '_')
        $perProd = [Environment]::GetEnvironmentVariable("VERSION_$upperId")
        if (-not [string]::IsNullOrEmpty($perProd)) {
            return $perProd.TrimStart('v')
        }
        if (-not [string]::IsNullOrEmpty($GlobalVersion)) {
            return $GlobalVersion.TrimStart('v')
        }
        $apiUrl = "https://api.github.com/repos/$($Product.Repo)/releases/latest"
        $release = Invoke-RestMethod -Uri $apiUrl -UseBasicParsing
        $tag = [string]$release.tag_name
        if ([string]::IsNullOrEmpty($tag)) {
            throw "could not read the latest release version for $($Product.Id) ($($Product.Repo)) from the GitHub API"
        }
        return $tag.TrimStart('v')
    }

    function Get-ExpectedSha256([string]$ChecksumsPath, [string]$AssetName) {
        $found = @()
        foreach ($line in Get-Content -LiteralPath $ChecksumsPath) {
            if ($line -match '^([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $AssetName) {
                $found += $Matches[1].ToLowerInvariant()
            }
        }
        if ($found.Count -ne 1) { throw "checksums.txt has no unique entry for $AssetName" }
        return $found[0]
    }

    function Install-WebtileBinary([string]$Binary, [string]$Dest, [string]$BinaryName) {
        $old = "$Dest.old"
        if (Test-Path -LiteralPath $Dest -PathType Leaf) {
            Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
            if (Test-Path -LiteralPath $old) { throw "$old is in use; close $BinaryName and run the install again" }
            Move-Item -LiteralPath $Dest -Destination $old -Force
        }
        try {
            Copy-Item -LiteralPath $Binary -Destination $Dest -Force
        }
        catch {
            if (Test-Path -LiteralPath $old -PathType Leaf) {
                Remove-Item -LiteralPath $Dest -Force -ErrorAction SilentlyContinue
                Move-Item -LiteralPath $old -Destination $Dest -Force
            }
            throw
        }
        Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
    }

    function Add-WebtileUserPath([string]$Folder) {
        if ([System.Environment]::OSVersion.Platform -ne [System.PlatformID]::Win32NT) { return $false }
        $wanted = $Folder.TrimEnd('\', '/')
        $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
        try {
            $raw = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $entries = @($raw -split ';' | Where-Object { $_ -ne '' })
            foreach ($entry in $entries) {
                $expanded = [Environment]::ExpandEnvironmentVariables($entry)
                if (($entry.TrimEnd('\', '/') -ieq $wanted) -or ($expanded.TrimEnd('\', '/') -ieq $wanted)) { return $false }
            }
            $newPath = (@($entries) + $Folder) -join ';'
            $key.SetValue('Path', $newPath, [Microsoft.Win32.RegistryValueKind]::ExpandString)
        }
        finally {
            $key.Close()
        }
        [Environment]::SetEnvironmentVariable('WEBTILE_PATH_REFRESH', '1', 'User')
        [Environment]::SetEnvironmentVariable('WEBTILE_PATH_REFRESH', $null, 'User')
        return $true
    }

    function Invoke-WebtileInstall {
        if ($Opts.Help) {
            Show-WebtileUsage
            return
        }
        if ($Opts.List) {
            Show-WebtileCatalog
            return
        }

        $rawProducts = $Opts.Products
        $productsSet = -not [string]::IsNullOrEmpty($rawProducts)
        if (-not $productsSet -and (Test-Path env:PRODUCTS)) {
            $rawProducts = $env:PRODUCTS
            $productsSet = $true
        }

        $selected = @()
        if ($productsSet) {
            $selected = Resolve-SelectedProducts $rawProducts $false
        }
        elseif (Test-WebtileInteractive) {
            Write-Output 'Available Webtile products:'
            for ($i = 0; $i -lt $WebtileCatalog.Count; $i++) {
                $item = $WebtileCatalog[$i]
                Write-Output ('  {0}) {1,-8} - {2} ({3})' -f ($i + 1), $item.Id, $item.Summary, $item.Binary)
            }
            Write-Output '  a) all      - Install all Webtile products'
            $answer = Read-Host 'Select products by number, name, or "all" (comma-separated, e.g. 1,2 or focus)'
            $trimmed = ''
            if ($null -ne $answer) { $trimmed = $answer.Trim().ToLowerInvariant() }
            if ($trimmed -eq '' -or $trimmed -eq 'q' -or $trimmed -eq 'quit') {
                Write-Output 'no products selected; nothing installed'
                return
            }
            $selected = Resolve-SelectedProducts $answer $true
        }
        else {
            Show-NonInteractiveGuidance
            return
        }

        $allowRoot = $Opts.AllowRoot -or ($env:ALLOW_ROOT -eq '1')
        $forceOverwrite = $Opts.Force -or ($env:FORCE -eq '1')
        $noSetup = $Opts.NoSetup -or ($env:NO_SETUP -eq '1')
        $yesFlag = $Opts.Yes -or ($env:YES -eq '1')
        $harness = $Opts.Harness
        if ([string]::IsNullOrEmpty($harness) -and -not [string]::IsNullOrEmpty($env:HARNESS)) {
            $harness = $env:HARNESS
        }
        $globalVersion = $Opts.Version
        if ([string]::IsNullOrEmpty($globalVersion) -and -not [string]::IsNullOrEmpty($env:VERSION)) {
            $globalVersion = $env:VERSION
        }
        $globalBaseUrl = $Opts.BaseUrl
        if ([string]::IsNullOrEmpty($globalBaseUrl) -and -not [string]::IsNullOrEmpty($env:BASE_URL)) {
            $globalBaseUrl = $env:BASE_URL
        }

        $arch = Get-WebtileArch
        if (Test-WebtileElevated) {
            if (-not $allowRoot) {
                throw 'refusing to run as Administrator; run it from your own account, or pass -AllowRoot / set ALLOW_ROOT=1'
            }
            Write-Warning 'running as Administrator because ALLOW_ROOT is set; the agents of this account will be configured'
        }

        $releaseArch = $arch
        if ($arch -eq 'arm64') {
            $releaseArch = 'amd64'
            Write-Output 'Windows ARM64 has no arm64 archive; installing the amd64 build, which runs under emulation.'
        }

        $installDir = $Opts.InstallDir
        if ([string]::IsNullOrEmpty($installDir)) { $installDir = $env:INSTALL_DIR }
        if ([string]::IsNullOrEmpty($installDir)) {
            if ([string]::IsNullOrEmpty($env:LOCALAPPDATA)) { throw 'LOCALAPPDATA is not set; set INSTALL_DIR' }
            $installDir = Join-Path $env:LOCALAPPDATA 'Programs\webtile'
        }
        $onSessionPath = @($env:Path -split ';' | Where-Object { $_.TrimEnd('\', '/') -ieq $installDir.TrimEnd('\', '/') }).Count -gt 0

        New-Item -ItemType Directory -Force -Path $installDir | Out-Null

        $installedPaths = @()
        $tmpRoot = Join-Path ([IO.Path]::GetTempPath()) ('webtile-install-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $tmpRoot | Out-Null
        try {
            foreach ($product in $selected) {
                $ver = Get-ProductVersion $product $globalVersion
                $exeName = "$($product.Binary).exe"
                $asset = "$($product.Binary)_${ver}_windows_${releaseArch}.zip"
                $upperId = $product.Id.ToUpperInvariant().Replace('-', '_')
                $perProdBase = [Environment]::GetEnvironmentVariable("BASE_URL_$upperId")

                $prodTmp = Join-Path $tmpRoot $product.Id
                New-Item -ItemType Directory -Path $prodTmp | Out-Null
                $sums = Join-Path $prodTmp 'checksums.txt'
                $archive = Join-Path $prodTmp $asset

                $httpsOnly = [string]::IsNullOrEmpty($perProdBase) -and [string]::IsNullOrEmpty($globalBaseUrl)
                $prodBase = ''
                if (-not [string]::IsNullOrEmpty($perProdBase)) {
                    $prodBase = $perProdBase.TrimEnd('/')
                    Get-WebtileFile "$prodBase/checksums.txt" $sums $false
                }
                elseif (-not [string]::IsNullOrEmpty($globalBaseUrl)) {
                    $rootBase = $globalBaseUrl.TrimEnd('/')
                    try {
                        Get-WebtileFile "$rootBase/$($product.Id)/checksums.txt" $sums $false
                        $prodBase = "$rootBase/$($product.Id)"
                    }
                    catch {
                        Get-WebtileFile "$rootBase/checksums.txt" $sums $false
                        $prodBase = $rootBase
                    }
                }
                else {
                    $prodBase = "https://github.com/$($product.Repo)/releases/download/v$ver"
                    Get-WebtileFile "$prodBase/checksums.txt" $sums $true
                }

                Get-WebtileFile "$prodBase/$asset" $archive $httpsOnly

                $expected = Get-ExpectedSha256 $sums $asset
                $actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
                if ($actual -ne $expected) { throw "SHA-256 mismatch for ${asset}: expected $expected, got $actual" }

                $extract = Join-Path $prodTmp 'extract'
                Expand-Archive -LiteralPath $archive -DestinationPath $extract -Force
                $binary = Join-Path $extract $exeName
                if (-not (Test-Path -LiteralPath $binary -PathType Leaf)) {
                    throw "archive $asset does not contain $exeName"
                }

                $dest = Join-Path $installDir $exeName
                if (Test-Path -LiteralPath $dest -PathType Container) {
                    throw "$dest is a folder; remove it or set INSTALL_DIR"
                }
                if ((Test-Path -LiteralPath $dest -PathType Leaf) -and ($dest -match '\\scoop\\') -and (-not $forceOverwrite)) {
                    throw "$dest is owned by Scoop; upgrade with: scoop update $($product.Binary), or pass -Force"
                }
                Install-WebtileBinary $binary $dest $exeName
                Write-Output "installed $($product.Binary) $ver to $dest"
                $installedPaths += [pscustomobject]@{ Binary = $product.Binary; Path = $dest }
            }
        }
        finally {
            Remove-Item -LiteralPath $tmpRoot -Recurse -Force -ErrorAction SilentlyContinue
        }

        if (-not $Opts.NoModifyPath) {
            $pathAdded = Add-WebtileUserPath $installDir
            if ($pathAdded) {
                Write-Output "added $installDir to your user PATH; open a new terminal to use installed Webtile commands elsewhere"
            }
        }
        else {
            Write-Output "note: -NoModifyPath set; user PATH was not changed ($installDir)"
        }

        $overallStatus = 0
        if ($noSetup) {
            foreach ($entry in $installedPaths) {
                Write-Output "setup skipped; run: $($entry.Binary) setup"
            }
        }
        else {
            $setupArgs = @('setup')
            if ($yesFlag) { $setupArgs += '--yes' }
            if (-not [string]::IsNullOrEmpty($harness)) { $setupArgs += @('--harness', $harness) }
            if ($Opts.DryRun) { $setupArgs += '--dry-run' }
            if ($allowRoot) { $setupArgs += '--allow-root' }

            foreach ($entry in $installedPaths) {
                & $entry.Path @setupArgs
                $setupStatus = $LASTEXITCODE
                if ($setupStatus -ne 0 -and $overallStatus -eq 0) {
                    $overallStatus = $setupStatus
                }
            }
        }

        if (-not $onSessionPath) {
            $env:Path = $env:Path + ';' + $installDir
        }
        if ($overallStatus -ne 0) {
            throw "setup exited with status $overallStatus"
        }
    }

    Invoke-WebtileInstall
} @{
    List         = $List.IsPresent
    Products     = $Products
    NoSetup      = $NoSetup.IsPresent
    Yes          = $Yes.IsPresent
    Harness      = $Harness
    DryRun       = $DryRun.IsPresent
    AllowRoot    = $AllowRoot.IsPresent
    NoModifyPath = $NoModifyPath.IsPresent
    InstallDir   = $InstallDir
    BaseUrl      = $BaseUrl
    Version      = $Version
    Force        = $Force.IsPresent
    Help         = $Help.IsPresent
}
