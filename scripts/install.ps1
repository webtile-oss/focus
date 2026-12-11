# Install the webtile-focus binary from a GitHub release on Windows, verifying its SHA-256 checksum first, then connect it to the
# agent tools on this machine with "webtile-focus setup".
#
# For installing multiple Webtile products together (for example scrape and focus), use the unified installer instead:
#   irm https://webtile.sh/install.ps1 | iex
#
# Standalone usage, in Windows PowerShell 5.1 or PowerShell 7:
#   irm https://raw.githubusercontent.com/webtile-oss/focus/main/scripts/install.ps1 | iex
#
# Environment variables, set them before the command to change the defaults:
#   VERSION      Release to install, with or without a leading v. Default: the latest release.
#   INSTALL_DIR  Destination folder. Default: $env:LOCALAPPDATA\Programs\webtile-focus.
#   BASE_URL     Folder URL that holds the release archive and checksums.txt. Default: the GitHub release of VERSION.
#                Set it to serve a release from another location, for example a local mirror or a test layout.
#   NO_SETUP     Set to 1 to skip "webtile-focus setup". Default: setup runs and asks before it changes anything.
#   ALLOW_ROOT   Set to 1 to allow a run as Administrator. Default: refused.
#   FORCE        Set to 1 to replace a webtile-focus.exe that a Scoop install owns.
#
# Windows ARM64 has no release archive of its own, so it installs the amd64 build, which runs under emulation.
#
# The whole script runs inside one script block, so "irm ... | iex" leaves the caller's preferences, functions and
# variables as they were. Failures are thrown, and the script never calls exit.
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'

    # WebtileFocusRepository is the GitHub repository that publishes the releases. The latest-release API and the download
    # folder both derive from it, so a fork changes this one line.
    $WebtileFocusRepository = 'webtile-oss/focus'
    $LatestReleaseApi = "https://api.github.com/repos/$WebtileFocusRepository/releases/latest"
    $ReleaseBaseUrl = "https://github.com/$WebtileFocusRepository/releases/download"

    # Get-WebtileFocusArch returns the architecture name of this process: amd64 or arm64.
    function Get-WebtileFocusArch {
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

    # Get-WebtileFocusVersion returns VERSION without a leading v, or the tag of the latest release when VERSION is not set.
    function Get-WebtileFocusVersion {
        if (-not [string]::IsNullOrEmpty($env:VERSION)) {
            return $env:VERSION.TrimStart('v')
        }
        $release = Invoke-RestMethod -Uri $LatestReleaseApi -UseBasicParsing
        $tag = [string]$release.tag_name
        if ([string]::IsNullOrEmpty($tag)) { throw 'could not read the latest release version from the GitHub API' }
        return $tag.TrimStart('v')
    }

    # Get-WebtileFocusFile downloads url to path and names the URL in the error when the download fails.
    function Get-WebtileFocusFile([string]$Url, [string]$Path, [bool]$HttpsOnly) {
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

    # Get-ExpectedSha256 returns the one SHA-256 that checksums.txt lists for asset. It fails when there is no such line, or
    # more than one.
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

    # Test-WebtileFocusElevated reports whether this process runs as Administrator. It is always false off Windows.
    function Test-WebtileFocusElevated {
        if ([System.Environment]::OSVersion.Platform -ne [System.PlatformID]::Win32NT) { return $false }
        $identity = [System.Security.Principal.WindowsIdentity]::GetCurrent()
        $principal = New-Object System.Security.Principal.WindowsPrincipal($identity)
        return $principal.IsInRole([System.Security.Principal.WindowsBuiltInRole]::Administrator)
    }

    # Add-WebtileFocusUserPath appends folder to the user PATH unless an entry already names it, raw or with its %VAR% names
    # expanded. The value stays REG_EXPAND_SZ and the existing entries stay unexpanded. It reports whether it changed PATH.
    # Off Windows there is no user registry, so it changes nothing and reports false.
    function Add-WebtileFocusUserPath([string]$Folder) {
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
        # Windows tells other programs about a changed user variable when the variable is set. A dummy variable is set and
        # cleared again, so that the change is announced without leaving anything behind.
        [Environment]::SetEnvironmentVariable('WEBTILE_FOCUS_PATH_REFRESH', '1', 'User')
        [Environment]::SetEnvironmentVariable('WEBTILE_FOCUS_PATH_REFRESH', $null, 'User')
        return $true
    }

    # Install-WebtileFocusBinary copies Binary to Dest. A running webtile-focus.exe cannot be overwritten, but Windows lets it be
    # renamed, so an existing Dest moves to Dest.old first. Dest.old is removed when nothing runs it any more.
    function Install-WebtileFocusBinary([string]$Binary, [string]$Dest) {
        $old = "$Dest.old"
        if (Test-Path -LiteralPath $Dest -PathType Leaf) {
            Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
            if (Test-Path -LiteralPath $old) { throw "$old is in use; close webtile-focus and run the install again" }
            Move-Item -LiteralPath $Dest -Destination $old -Force
        }
        try {
            Copy-Item -LiteralPath $Binary -Destination $Dest -Force
        }
        catch {
            # Put the previous binary back, so that a failed copy leaves webtile-focus where it was.
            if (Test-Path -LiteralPath $old -PathType Leaf) {
                Remove-Item -LiteralPath $Dest -Force -ErrorAction SilentlyContinue
                Move-Item -LiteralPath $old -Destination $Dest -Force
            }
            throw
        }
        Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
    }

    function Invoke-WebtileFocusInstall {
        $arch = Get-WebtileFocusArch
        if (Test-WebtileFocusElevated) {
            if ($env:ALLOW_ROOT -ne '1') {
                throw 'refusing to run as Administrator; run it from your own account, or set ALLOW_ROOT=1'
            }
            Write-Warning 'running as Administrator because ALLOW_ROOT=1; the agents of this account will be configured'
        }

        $version = Get-WebtileFocusVersion
        $releaseArch = $arch
        if ($arch -eq 'arm64') {
            $releaseArch = 'amd64'
            Write-Output 'Windows ARM64 has no arm64 archive; installing the amd64 build, which runs under emulation.'
        }
        $asset = "webtile-focus_${version}_windows_${releaseArch}.zip"
        $baseUrl = $env:BASE_URL
        $httpsOnly = [string]::IsNullOrEmpty($baseUrl)
        if ($httpsOnly) { $baseUrl = "$ReleaseBaseUrl/v$version" }
        $baseUrl = $baseUrl.TrimEnd('/')

        $installDir = $env:INSTALL_DIR
        if ([string]::IsNullOrEmpty($installDir)) {
            if ([string]::IsNullOrEmpty($env:LOCALAPPDATA)) { throw 'LOCALAPPDATA is not set; set INSTALL_DIR' }
            $installDir = Join-Path $env:LOCALAPPDATA 'Programs\webtile-focus'
        }
        $dest = Join-Path $installDir 'webtile-focus.exe'
        # Read before anything changes: setup registers the bare name only when this session already has the folder on PATH.
        $onSessionPath = @($env:Path -split ';' | Where-Object { $_.TrimEnd('\', '/') -ieq $installDir.TrimEnd('\', '/') }).Count -gt 0

        $tmp = Join-Path ([IO.Path]::GetTempPath()) ('webtile-focus-install-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $tmp | Out-Null
        try {
            $archive = Join-Path $tmp $asset
            $sums = Join-Path $tmp 'checksums.txt'
            Get-WebtileFocusFile "$baseUrl/$asset" $archive $httpsOnly
            Get-WebtileFocusFile "$baseUrl/checksums.txt" $sums $httpsOnly

            $expected = Get-ExpectedSha256 $sums $asset
            $actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
            if ($actual -ne $expected) { throw "SHA-256 mismatch for ${asset}: expected $expected, got $actual" }

            $extract = Join-Path $tmp 'extract'
            Expand-Archive -LiteralPath $archive -DestinationPath $extract -Force
            $binary = Join-Path $extract 'webtile-focus.exe'
            if (-not (Test-Path -LiteralPath $binary -PathType Leaf)) { throw "archive $asset does not contain webtile-focus.exe" }

            if (Test-Path -LiteralPath $dest -PathType Container) { throw "$dest is a folder; remove it or set INSTALL_DIR" }
            if ((Test-Path -LiteralPath $dest -PathType Leaf) -and ($dest -match '\\scoop\\') -and ($env:FORCE -ne '1')) {
                throw "$dest is owned by Scoop; upgrade with: scoop update webtile-focus, or set FORCE=1"
            }
            New-Item -ItemType Directory -Force -Path $installDir | Out-Null
            Install-WebtileFocusBinary $binary $dest
        }
        finally {
            # Remove only the folder this run created under the temporary directory.
            Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
        }

        Write-Output "installed webtile-focus $version to $dest"

        $pathAdded = Add-WebtileFocusUserPath $installDir
        if ($pathAdded) {
            Write-Output "added $installDir to your user PATH; open a new terminal to use webtile-focus elsewhere"
        }

        # setup runs before this session's PATH gets the folder. A folder that was missing from the session PATH is then
        # registered by its absolute path, which works for every agent, even in terminals that are already open.
        $setupStatus = 0
        if ($env:NO_SETUP -eq '1') {
            Write-Output 'setup skipped; run: webtile-focus setup'
        }
        else {
            $setupArgs = @('setup')
            if ($env:ALLOW_ROOT -eq '1') {
                $setupArgs += '--allow-root'
            }
            & $dest @setupArgs
            $setupStatus = $LASTEXITCODE
        }
        if (-not $onSessionPath) {
            $env:Path = $env:Path + ';' + $installDir
        }
        if ($setupStatus -ne 0) { throw "webtile-focus setup exited with status $setupStatus" }
    }

    Invoke-WebtileFocusInstall
}
