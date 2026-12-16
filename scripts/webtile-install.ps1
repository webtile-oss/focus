# Unified installer for Webtile products on Windows (https://webtile.sh/install.ps1).
#
# Installs or uninstalls one or more Webtile binaries from GitHub releases, verifies each SHA-256
# checksum against checksums.txt, updates the user PATH once when needed, coordinates setup
# (Q5: single combined preview + single confirmation across multiple products), strips ANSI
# escape codes from relayed setup output, and prints a final product x harness summary table.
#
# Exit codes:
#   0  All selected binaries installed and verified, and setup succeeded (or was skipped cleanly).
#   1  Fatal install or uninstall failure (download, SHA-256 verification, extraction, or safety guard).
#   2  Usage error (invalid or conflicting flags, unknown product, or refused Administrator invocation).
#   3  Partial failure: all selected binaries installed and verified, but one or more setup steps failed.
param(
    [switch]$List,
    [string]$Products = '',
    [switch]$All,
    [string]$Uninstall = '',
    [string]$Dir = '',
    [switch]$NoSetup,
    [switch]$Yes,
    [string]$Harness = '',
    [string]$Hooks = '',
    [string]$UpdateCheck = '',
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

    # Product catalog (synced with catalog.json)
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

    function Show-WebtileUsage {
        Write-Output 'Usage: webtile-install.ps1 [-List] [-Products <csv|all>] [-All] [-Uninstall <csv|all>] [-Dir <path>] [-NoSetup] [-Yes] [-Harness <csv>] [-Hooks <on|off>] [-UpdateCheck <on|off>] [-DryRun] [-AllowRoot] [-NoModifyPath]'
        Write-Output ''
        Write-Output 'Exit codes:'
        Write-Output '  0  Success (all selected binaries installed and verified; setup succeeded or skipped)'
        Write-Output '  1  Fatal install/uninstall failure (download, SHA-256 verification, extraction, or safety guard)'
        Write-Output '  2  Usage error (invalid or conflicting arguments, unknown product, or refused Administrator run)'
        Write-Output '  3  Partial failure (all selected binaries installed and verified, but one or more setup steps failed)'
    }

    function Throw-WebtileUsage([string]$Message) {
        throw (New-Object System.ArgumentException($Message))
    }

    function Remove-WebtileAnsi([string]$Text) {
        if ([string]::IsNullOrEmpty($Text)) { return '' }
        $clean = [regex]::Replace($Text, '\x1b\[[0-9:;<=>?]*[ -/]*[@-~]', '')
        $clean = [regex]::Replace($clean, '\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)', '')
        $clean = [regex]::Replace($clean, '\x1b[ -/]*[0-~]', '')
        return $clean
    }

    function Format-WebtileWinArg([string]$Arg) {
        if ($null -eq $Arg -or $Arg.Length -eq 0) { return '""' }
        if ($Arg -notmatch '[\s"]') { return $Arg }
        $sb = New-Object System.Text.StringBuilder
        [void]$sb.Append('"')
        $bsCount = 0
        for ($i = 0; $i -lt $Arg.Length; $i++) {
            $ch = $Arg[$i]
            if ($ch -eq '\') {
                $bsCount++
            }
            elseif ($ch -eq '"') {
                [void]$sb.Append('\', ($bsCount * 2) + 1)
                [void]$sb.Append('"')
                $bsCount = 0
            }
            else {
                if ($bsCount -gt 0) {
                    [void]$sb.Append('\', $bsCount)
                    $bsCount = 0
                }
                [void]$sb.Append($ch)
            }
        }
        if ($bsCount -gt 0) {
            [void]$sb.Append('\', $bsCount * 2)
        }
        [void]$sb.Append('"')
        return $sb.ToString()
    }

    function Invoke-WebtileProcess([string]$FilePath, [string[]]$Arguments, [bool]$RelayOutput) {
        $psi = New-Object System.Diagnostics.ProcessStartInfo
        $psi.FileName = $FilePath
        $psi.UseShellExecute = $false
        $psi.RedirectStandardOutput = $true
        $psi.RedirectStandardError = $true
        $psi.CreateNoWindow = $true
        if ($null -ne $psi.PSObject.Properties['ArgumentList']) {
            foreach ($a in $Arguments) {
                [void]$psi.ArgumentList.Add([string]$a)
            }
        }
        else {
            $quoted = @()
            foreach ($a in $Arguments) {
                $quoted += (Format-WebtileWinArg ([string]$a))
            }
            $psi.Arguments = $quoted -join ' '
        }
        $proc = New-Object System.Diagnostics.Process
        $proc.StartInfo = $psi
        try {
            [void]$proc.Start()
            $outTask = $proc.StandardOutput.ReadToEndAsync()
            $errTask = $proc.StandardError.ReadToEndAsync()
            $proc.WaitForExit()
            $rawOut = $outTask.GetAwaiter().GetResult()
            $rawErr = $errTask.GetAwaiter().GetResult()
            $code = $proc.ExitCode
        }
        catch {
            $errMsg = Remove-WebtileAnsi $_.Exception.Message
            if ($RelayOutput -and -not [string]::IsNullOrEmpty($errMsg)) {
                [Console]::Error.WriteLine($errMsg)
            }
            return [pscustomobject]@{
                ExitCode = 1
                Stdout   = ''
                Stderr   = $errMsg
            }
        }
        finally {
            $proc.Dispose()
        }
        $cleanOut = Remove-WebtileAnsi $rawOut
        $cleanErr = Remove-WebtileAnsi $rawErr
        if ($RelayOutput) {
            if (-not [string]::IsNullOrEmpty($cleanOut)) {
                $outLines = ($cleanOut -replace "`r`n", "`n") -split "`n"
                if ($outLines.Count -gt 0 -and $outLines[$outLines.Count - 1] -eq '') {
                    if ($outLines.Count -eq 1) { $outLines = @() } else { $outLines = $outLines[0..($outLines.Count - 2)] }
                }
                foreach ($line in $outLines) {
                    Write-Output ($line.TrimEnd("`r"))
                }
            }
            if (-not [string]::IsNullOrEmpty($cleanErr)) {
                $errLines = ($cleanErr -replace "`r`n", "`n") -split "`n"
                if ($errLines.Count -gt 0 -and $errLines[$errLines.Count - 1] -eq '') {
                    if ($errLines.Count -eq 1) { $errLines = @() } else { $errLines = $errLines[0..($errLines.Count - 2)] }
                }
                foreach ($line in $errLines) {
                    [Console]::Error.WriteLine($line.TrimEnd("`r"))
                }
            }
        }
        return [pscustomobject]@{
            ExitCode = $code
            Stdout   = $cleanOut
            Stderr   = $cleanErr
        }
    }

    function Test-WebtileSupportsHooks([string]$BinPath) {
        try {
            $res = Invoke-WebtileProcess $BinPath @('setup', '--help') $false
            $helpText = $res.Stdout + "`n" + $res.Stderr
            return $helpText -match '(?m)(^|\s)--?hooks(\s|=|$)'
        }
        catch {
            return $false
        }
    }

    function Resolve-HarnessId([string]$Label) {
        switch ($Label) {
            'Claude Code (claude)' { return 'claude' }
            'Antigravity (agy)' { return 'agy' }
            'Codex CLI (codex)' { return 'codex' }
            'Grok Build (grok)' { return 'grok' }
            'Grok Build / Cursor (grok, ~/.cursor/mcp.json)' { return 'grok' }
            'Pi (pi)' { return 'pi' }
            'opencode (opencode)' { return 'opencode' }
        }
        if ($Label.StartsWith('Agent skill', [System.StringComparison]::Ordinal) -or $Label.EndsWith(' hooks', [System.StringComparison]::Ordinal)) {
            return ''
        }
        if ($Label -match ' \(([a-z][a-z0-9_-]*)\)$') {
            $candidate = $Matches[1]
            if ($candidate -ne 'previous') { return $candidate }
        }
        return ''
    }

    function ConvertTo-WebtileSetupSummary([string]$ProductId, [int]$ExitCode, [string]$StdoutText, [string]$StderrText) {
        $harnessOrder = @()
        $harnessSeen = @{}
        $harnessState = @{}
        $failLines = @()
        $errLines = @()
        $noApply = $false

        $outLines = @(($StdoutText -replace "`r`n", "`n") -split "`n")
        foreach ($rawLine in $outLines) {
            $line = $rawLine.TrimEnd("`r")
            if ($line.IndexOf('No terminal to answer on', [System.StringComparison]::Ordinal) -ge 0 -or
                $line -eq 'Nothing was changed.' -or
                $line -eq 'No tools were changed.') {
                $noApply = $true
            }
            if ([string]::IsNullOrEmpty($line) -or $line -match '^[ \t]') { continue }
            $colonIdx = $line.IndexOf(':')
            if ($colonIdx -lt 0) { continue }
            $label = $line.Substring(0, $colonIdx)
            $rest = $line.Substring($colonIdx + 1).TrimStart(' ', "`t")
            $h = Resolve-HarnessId $label
            if ([string]::IsNullOrEmpty($h)) {
                if ($rest -match '^failed([, (]|$)') {
                    $failLines += ($label + ': ' + $rest).Trim()
                }
                continue
            }
            if (-not $harnessSeen.ContainsKey($h)) {
                $harnessSeen[$h] = $true
                $harnessOrder += $h
            }
            if ($rest -match '^added([, (]|$)') {
                $harnessState[$h] = 'added'
            }
            elseif ($rest -match '^already added([, ;]|$)') {
                $harnessState[$h] = 'already added'
            }
            elseif ($rest -match '^updated([, (]|$)') {
                $harnessState[$h] = 'updated'
            }
            elseif ($rest -match '^skipped([, (]|$)' -or $rest -match '^by hand([, (]|$)') {
                $harnessState[$h] = 'skipped'
            }
            elseif ($rest -match '^failed([, (]|$)') {
                $harnessState[$h] = 'failed'
                if ($rest -match '^failed,[ \t]*') {
                    $failLines += ($label + ': ' + $rest).Trim()
                }
            }
            elseif ($rest -match '^(add|update|remove)([ (]|$)') {
                if (-not $harnessState.ContainsKey($h)) {
                    $harnessState[$h] = 'planned'
                }
            }
        }

        $stderrSplit = @(($StderrText -replace "`r`n", "`n") -split "`n")
        foreach ($rawErr in $stderrSplit) {
            $ln = ($rawErr.TrimEnd("`r") -replace "`t", ' ').Trim()
            if (-not [string]::IsNullOrEmpty($ln)) {
                $errLines += $ln
            }
        }

        foreach ($h in $harnessOrder) {
            if ($harnessState.ContainsKey($h) -and $harnessState[$h] -eq 'planned') {
                if ($ExitCode -ne 0) { $harnessState[$h] = 'failed' } else { $harnessState[$h] = 'skipped' }
            }
        }

        $prodStatus = 'ok'
        if ($ExitCode -ne 0) {
            $prodStatus = 'failed'
        }
        elseif ($noApply) {
            $prodStatus = 'skipped'
        }

        $details = @()
        if ($ExitCode -ne 0) {
            if ($errLines.Count -gt 0) {
                $limit = [Math]::Min($errLines.Count, 8)
                for ($i = 0; $i -lt $limit; $i++) { $details += $errLines[$i] }
            }
            elseif ($failLines.Count -gt 0) {
                $limit = [Math]::Min($failLines.Count, 8)
                for ($i = 0; $i -lt $limit; $i++) { $details += $failLines[$i] }
            }
            else {
                $details += "setup exited with status $ExitCode"
            }
        }

        return [pscustomobject]@{
            ProductId    = $ProductId
            SetupStatus  = $prodStatus
            HarnessOrder = $harnessOrder
            HarnessState = $harnessState
            Failures     = $details
        }
    }

    function Write-WebtileSummaryTable($Selected, $InstallStatus, $SetupSummaries, [int]$ExitCode, [string]$InstallReason, [string[]]$FailedSetupProds) {
        $seenHarnesses = @{}
        $rawHarnesses = @()
        foreach ($product in $Selected) {
            $sum = $SetupSummaries[$product.Id]
            if ($null -ne $sum -and $null -ne $sum.HarnessOrder) {
                foreach ($h in $sum.HarnessOrder) {
                    if (-not $seenHarnesses.ContainsKey($h)) {
                        $seenHarnesses[$h] = $true
                        $rawHarnesses += $h
                    }
                }
            }
        }

        $harnesses = @()
        $added = @{}
        foreach ($c in @('claude', 'agy', 'codex', 'grok', 'pi', 'opencode')) {
            if ($seenHarnesses.ContainsKey($c)) {
                $harnesses += $c
                $added[$c] = $true
            }
        }
        foreach ($h in $rawHarnesses) {
            if (-not $added.ContainsKey($h)) {
                $harnesses += $h
                $added[$h] = $true
            }
        }

        $headers = @('PRODUCT', 'INSTALL', 'SETUP')
        foreach ($h in $harnesses) {
            $headers += $h.ToUpperInvariant()
        }
        $widths = @()
        foreach ($hdr in $headers) { $widths += $hdr.Length }

        $rows = @()
        $allSetupSkipped = $true
        foreach ($product in $Selected) {
            $prodId = $product.Id
            $iStat = if ($InstallStatus.ContainsKey($prodId)) { $InstallStatus[$prodId] } else { 'not run' }
            $sum = $SetupSummaries[$prodId]
            $sStat = if ($null -ne $sum) { $sum.SetupStatus } else { 'not run' }
            if ($sStat -ne 'skipped') { $allSetupSkipped = $false }
            $row = @($prodId, $iStat, $sStat)
            foreach ($h in $harnesses) {
                if ($null -ne $sum -and $null -ne $sum.HarnessState -and $sum.HarnessState.ContainsKey($h)) {
                    $row += [string]$sum.HarnessState[$h]
                }
                else {
                    $row += '-'
                }
            }
            for ($c = 0; $c -lt $row.Count; $c++) {
                if ($row[$c].Length -gt $widths[$c]) { $widths[$c] = $row[$c].Length }
            }
            $rows += ,$row
        }

        Write-Output ''
        Write-Output 'Summary:'
        $hdrParts = @()
        $dashParts = @()
        for ($c = 0; $c -lt $headers.Count; $c++) {
            if ($c -lt ($headers.Count - 1)) {
                $hdrParts += $headers[$c].PadRight($widths[$c])
            }
            else {
                $hdrParts += $headers[$c]
            }
            $dashParts += ('-' * $widths[$c])
        }
        Write-Output ($hdrParts -join '  ')
        Write-Output ($dashParts -join '  ')
        foreach ($row in $rows) {
            $parts = @()
            for ($c = 0; $c -lt $row.Count; $c++) {
                if ($c -lt ($row.Count - 1)) {
                    $parts += $row[$c].PadRight($widths[$c])
                }
                else {
                    $parts += $row[$c]
                }
            }
            Write-Output ($parts -join '  ')
        }

        $anyFailDetails = $false
        foreach ($product in $Selected) {
            $sum = $SetupSummaries[$product.Id]
            if ($null -ne $sum -and $sum.Failures.Count -gt 0) {
                if (-not $anyFailDetails) {
                    Write-Output ''
                    Write-Output 'Setup failures (all selected binaries installed and verified):'
                    $anyFailDetails = $true
                }
                foreach ($msg in $sum.Failures) {
                    Write-Output ("  - $($product.Id): $msg")
                }
            }
        }

        Write-Output ''
        if ($ExitCode -eq 0) {
            if ($allSetupSkipped) {
                Write-Output 'All selected binaries installed and verified; setup skipped (exit 0).'
            }
            else {
                Write-Output 'All selected binaries installed and verified; setup completed (exit 0).'
            }
        }
        elseif ($ExitCode -eq 1) {
            if (-not [string]::IsNullOrEmpty($InstallReason)) {
                Write-Output ("Install failed (exit 1): $InstallReason")
            }
            else {
                Write-Output 'Install failed (exit 1).'
            }
        }
        elseif ($ExitCode -eq 3) {
            $failedList = ($FailedSetupProds -join ' ')
            Write-Output ("Partial setup failure (exit 3): all selected binaries installed and verified, but setup failed for: $failedList.")
            Write-Output 'Re-run "<binary> setup" after resolving the errors above.'
        }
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
                    Throw-WebtileUsage "unknown product number: $tok"
                }
                $item = $WebtileCatalog[$idx - 1]
            }
            else {
                $item = Get-CatalogProduct $norm
                if ($null -eq $item) {
                    $validIds = ($WebtileCatalog | ForEach-Object { $_.Id }) -join ', '
                    Throw-WebtileUsage "unknown product: $tok (valid products: $validIds, all; run with -List to inspect)"
                }
            }
            if (-not $seen.ContainsKey($item.Id)) {
                $seen[$item.Id] = $true
                $selected += $item
            }
        }
        if ($selected.Count -eq 0) {
            Throw-WebtileUsage 'no products selected; specify -Products <list|all> or run with -List'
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
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products search -Yes'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -Products scrape,search -Yes'
        Write-Output '  & ([scriptblock]::Create((irm https://webtile.sh/install.ps1))) -All -Yes'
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

    function Test-IsReparsePoint([string]$Path) {
        $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
        if ($null -eq $item) { return $false }
        return [bool]($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint)
    }

    function Test-IsPackageManagerPath([string]$Path) {
        $norm = $Path.Replace('/', '\')
        foreach ($seg in @('\scoop\', '\chocolatey\', '\ProgramData\chocolatey\', '\Windows\', '\Program Files\', '\Program Files (x86)\', '\go\bin\')) {
            if ($norm.IndexOf($seg, [System.StringComparison]::OrdinalIgnoreCase) -ge 0) {
                return $true
            }
        }
        return $false
    }

    function Test-HasWebtileMarker([string]$Path, [string]$Repo) {
        if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) { return $false }
        $bytes = [System.IO.File]::ReadAllBytes($Path)
        $text = [System.Text.Encoding]::ASCII.GetString($bytes)
        return $text.IndexOf("github.com/$Repo", [System.StringComparison]::Ordinal) -ge 0
    }

    function Stop-WebtileDaemon([string]$DestPath) {
        if ([string]::IsNullOrEmpty($DestPath)) { return }
        $resolvedDest = $DestPath
        try {
            $resolvedDest = [System.IO.Path]::GetFullPath($DestPath)
        }
        catch {
            $resolvedDest = $DestPath
        }
        $procName = [System.IO.Path]::GetFileNameWithoutExtension($resolvedDest)
        $cimFailed = $false
        try {
            $exeFilter = ($procName + '.exe').Replace("'", "''")
            $cimProcs = @(Get-CimInstance Win32_Process -Filter "Name = '$exeFilter'" -ErrorAction Stop)
            foreach ($cp in $cimProcs) {
                $exePath = [string]$cp.ExecutablePath
                $cmdLine = [string]$cp.CommandLine
                if (-not [string]::IsNullOrEmpty($exePath) -and (($exePath -ieq $resolvedDest) -or ($exePath -ieq $DestPath)) -and ($cmdLine -match '\bserve\b')) {
                    try {
                        $p = Get-Process -Id ([int]$cp.ProcessId) -ErrorAction SilentlyContinue
                        if ($null -ne $p) {
                            $p.CloseMainWindow() | Out-Null
                            if (-not $p.WaitForExit(1500)) {
                                Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
                                $p.WaitForExit(1500) | Out-Null
                            }
                        }
                    }
                    catch {
                        # Ignore already-exited or inaccessible processes.
                    }
                }
            }
        }
        catch {
            $cimFailed = $true
        }
        if ($cimFailed) {
            $procs = @(Get-Process -Name $procName -ErrorAction SilentlyContinue | Where-Object {
                $pPath = ''
                try { $pPath = [string]$_.Path } catch { $pPath = '' }
                -not [string]::IsNullOrEmpty($pPath) -and (($pPath -ieq $resolvedDest) -or ($pPath -ieq $DestPath))
            })
            foreach ($p in $procs) {
                try {
                    $p.CloseMainWindow() | Out-Null
                    if (-not $p.WaitForExit(1500)) {
                        Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
                        $p.WaitForExit(1500) | Out-Null
                    }
                }
                catch {
                    # Ignore already-exited or inaccessible processes.
                }
            }
        }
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

    function Remove-FromUserPathIfEmpty([string]$InstallDir) {
        if ([System.Environment]::OSVersion.Platform -ne [System.PlatformID]::Win32NT) { return $false }
        foreach ($item in $WebtileCatalog) {
            $candidate = Join-Path $InstallDir "$($item.Binary).exe"
            if (Test-Path -LiteralPath $candidate) { return $false }
        }
        $wanted = $InstallDir.TrimEnd('\', '/')
        $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        if ($null -eq $key) { return $false }
        try {
            $raw = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $entries = @($raw -split ';' | Where-Object { $_ -ne '' })
            $kept = @()
            $removed = $false
            foreach ($entry in $entries) {
                $expanded = [Environment]::ExpandEnvironmentVariables($entry)
                if (($entry.TrimEnd('\', '/') -ieq $wanted) -or ($expanded.TrimEnd('\', '/') -ieq $wanted)) {
                    $removed = $true
                }
                else {
                    $kept += $entry
                }
            }
            if (-not $removed) { return $false }
            $key.SetValue('Path', ($kept -join ';'), [Microsoft.Win32.RegistryValueKind]::ExpandString)
        }
        finally {
            $key.Close()
        }
        [Environment]::SetEnvironmentVariable('WEBTILE_PATH_REFRESH', '1', 'User')
        [Environment]::SetEnvironmentVariable('WEBTILE_PATH_REFRESH', $null, 'User')
        return $true
    }

    function Invoke-WebtileInstall($ExitState) {
        if ($Opts.Help) {
            Show-WebtileUsage
            return
        }
        if ($Opts.List) {
            Show-WebtileCatalog
            return
        }

        $allowRoot = $Opts.AllowRoot -or ($env:ALLOW_ROOT -eq '1')
        $forceOverwrite = $Opts.Force -or ($env:FORCE -eq '1')
        $noSetup = $Opts.NoSetup -or ($env:NO_SETUP -eq '1')
        $yesFlag = $Opts.Yes -or ($env:YES -eq '1')

        $hooksOpt = $Opts.Hooks
        if (-not [string]::IsNullOrEmpty($hooksOpt) -and $hooksOpt -notin @('on', 'off')) {
            Throw-WebtileUsage "-Hooks must be on or off (got: $hooksOpt)"
        }
        if (-not [string]::IsNullOrEmpty($Opts.UpdateCheck) -and $Opts.UpdateCheck -notin @('on', 'off')) {
            Throw-WebtileUsage "-UpdateCheck must be on or off (got: $($Opts.UpdateCheck))"
        }
        if ((-not [string]::IsNullOrEmpty($Opts.Products) -or $Opts.All) -and -not [string]::IsNullOrEmpty($Opts.Uninstall)) {
            Throw-WebtileUsage '-Products and -Uninstall cannot be used together'
        }

        $installDir = $Opts.Dir
        if ([string]::IsNullOrEmpty($installDir)) { $installDir = $Opts.InstallDir }
        if ([string]::IsNullOrEmpty($installDir)) { $installDir = $env:INSTALL_DIR }
        if ([string]::IsNullOrEmpty($installDir)) {
            if ([string]::IsNullOrEmpty($env:LOCALAPPDATA)) { throw 'LOCALAPPDATA is not set; set INSTALL_DIR' }
            $installDir = Join-Path $env:LOCALAPPDATA 'Programs\webtile'
        }

        if (-not [string]::IsNullOrEmpty($Opts.Uninstall)) {
            if (Test-WebtileElevated -and -not $allowRoot) {
                Throw-WebtileUsage 'refusing to run as Administrator; pass -AllowRoot / set ALLOW_ROOT=1'
            }
            $toRemove = Resolve-SelectedProducts $Opts.Uninstall $false
            if ($Opts.DryRun) {
                foreach ($product in $toRemove) {
                    $dest = Join-Path $installDir "$($product.Binary).exe"
                    Write-Output "$($product.Id): would run $($product.Binary) setup --undo --yes and remove $dest"
                }
                return
            }
            if (-not $yesFlag) {
                if (-not (Test-WebtileInteractive)) { Throw-WebtileUsage 'uninstall requires -Yes in non-interactive runs' }
                $ans = Read-Host "Uninstall $($Opts.Uninstall) from $installDir? [y/N]"
                if ($ans -notin @('y', 'Y', 'yes', 'YES', 'Yes')) { return }
            }
            foreach ($product in $toRemove) {
                $dest = Join-Path $installDir "$($product.Binary).exe"
                $item = Get-Item -LiteralPath $dest -Force -ErrorAction SilentlyContinue
                if ($null -eq $item) {
                    Write-Output "$($product.Binary): not installed at $dest"
                    continue
                }
                if ($item.PSIsContainer) {
                    throw "$dest is a folder; refusing to remove"
                }
                $safeToExec = $true
                if (Test-IsReparsePoint $dest) {
                    $safeToExec = $false
                    if (-not $forceOverwrite) {
                        throw "$dest is a symlink/reparse point not owned by webtile-install; remove it or pass -Force"
                    }
                    Write-Warning "removing reparse point $dest"
                }
                if (Test-IsPackageManagerPath $dest) {
                    $safeToExec = $false
                    if (-not $forceOverwrite) {
                        throw "$dest is in a package-manager path; uninstall with your package manager or pass -Force"
                    }
                    Write-Warning "removing package-managed path $dest"
                }
                if (-not (Test-IsReparsePoint $dest) -and -not (Test-HasWebtileMarker $dest $product.Repo)) {
                    $safeToExec = $false
                    if (-not $forceOverwrite) {
                        throw "$dest does not carry github.com/$($product.Repo) marker; refusing to remove (pass -Force to override)"
                    }
                    Write-Warning "removing unmarked file $dest without executing it"
                }
                if (-not $noSetup -and $safeToExec) {
                    $undoRes = Invoke-WebtileProcess $dest @('setup', '--undo', '--yes') $true
                    if ($undoRes.ExitCode -ne 0) {
                        Write-Warning "setup --undo exited with status $($undoRes.ExitCode) for $($product.Binary)"
                    }
                }
                if ($safeToExec) {
                    Stop-WebtileDaemon $dest
                }
                Remove-Item -LiteralPath $dest -Force
                Write-Output "removed $($product.Binary) from $dest"
            }
            if (-not $Opts.NoModifyPath) {
                if (Remove-FromUserPathIfEmpty $installDir) {
                    Write-Output "removed $installDir from your user PATH"
                }
            }
            return
        }

        $rawProducts = $Opts.Products
        if ($Opts.All) { $rawProducts = 'all' }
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
            $answer = Read-Host 'Select products by number, name, or "all" (comma-separated, e.g. 1,3 or search)'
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

        if ($Opts.DryRun) {
            foreach ($product in $selected) {
                Write-Output "$($product.Id): would install $($product.Binary) ($($product.Repo)) to $installDir"
            }
            return
        }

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
                Throw-WebtileUsage 'refusing to run as Administrator; run it from your own account, or pass -AllowRoot / set ALLOW_ROOT=1'
            }
            Write-Warning 'running as Administrator because ALLOW_ROOT is set; the agents of this account will be configured'
        }

        $releaseArch = $arch
        if ($arch -eq 'arm64') {
            $releaseArch = 'amd64'
            Write-Output 'Windows ARM64 has no arm64 archive; installing the amd64 build, which runs under emulation.'
        }

        $onSessionPath = @($env:Path -split ';' | Where-Object { $_.TrimEnd('\', '/') -ieq $installDir.TrimEnd('\', '/') }).Count -gt 0
        New-Item -ItemType Directory -Force -Path $installDir | Out-Null

        $installedPaths = @()
        $installStatus = @{}
        $setupSummaries = @{}
        $installFailed = $false
        $installFailReason = ''

        $tmpRoot = Join-Path ([IO.Path]::GetTempPath()) ('webtile-install-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $tmpRoot | Out-Null
        try {
            foreach ($product in $selected) {
                if ($installFailed) {
                    $installStatus[$product.Id] = 'not run'
                    continue
                }
                try {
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
                    if ((Test-IsReparsePoint $binary) -or -not (Test-Path -LiteralPath $binary -PathType Leaf)) {
                        throw "archive $asset does not contain regular $exeName"
                    }

                    $dest = Join-Path $installDir $exeName
                    if (Test-Path -LiteralPath $dest -PathType Container) {
                        throw "$dest is a folder; remove it or set INSTALL_DIR"
                    }
                    if (Test-IsPackageManagerPath $dest) {
                        if (-not $forceOverwrite) {
                            throw "$dest is in a package-manager path; upgrade with your package manager or pass -Force"
                        }
                        Write-Warning "overwriting package-managed path $dest"
                    }
                    if (Test-IsReparsePoint $dest) {
                        if (-not $forceOverwrite) {
                            throw "$dest is a symlink/reparse point not owned by webtile-install; remove it or pass -Force"
                        }
                        Write-Warning "replacing reparse point $dest"
                        Remove-Item -LiteralPath $dest -Force
                    }
                    elseif ((Test-Path -LiteralPath $dest -PathType Leaf) -and (-not (Test-HasWebtileMarker $dest $product.Repo))) {
                        if (-not $forceOverwrite) {
                            throw "$dest already exists and does not appear to be $($product.Binary); remove it or pass -Force"
                        }
                        Write-Warning "overwriting existing file $dest"
                    }
                    # A daemon left running keeps serving the old build (and newer clients may refuse it), so stop
                    # it while its path still matches; the next use starts the new version.
                    if (Test-Path -LiteralPath $dest -PathType Leaf) {
                        Stop-WebtileDaemon $dest
                    }
                    Install-WebtileBinary $binary $dest $exeName
                    Write-Output "installed $($product.Binary) $ver to $dest"
                    $installStatus[$product.Id] = 'installed'
                    $installedPaths += [pscustomobject]@{ Id = $product.Id; Binary = $product.Binary; Path = $dest }
                }
                catch {
                    $installFailed = $true
                    $installFailReason = Remove-WebtileAnsi $_.Exception.Message
                    $installStatus[$product.Id] = 'failed'
                    [Console]::Error.WriteLine('webtile-install: ' + $installFailReason)
                }
            }
        }
        finally {
            Remove-Item -LiteralPath $tmpRoot -Recurse -Force -ErrorAction SilentlyContinue
        }

        if ($installFailed) {
            Write-WebtileSummaryTable $selected $installStatus $setupSummaries 1 $installFailReason @()
            $ExitState.Code = 1
            return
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

        $failedSetupProds = @()
        if ($noSetup) {
            foreach ($entry in $installedPaths) {
                Write-Output "setup skipped; run: $($entry.Binary) setup"
                $setupSummaries[$entry.Id] = [pscustomobject]@{
                    ProductId    = $entry.Id
                    SetupStatus  = 'skipped'
                    HarnessOrder = @()
                    HarnessState = @{}
                    Failures     = @()
                }
            }
        }
        else {
            $setupArgs = @('setup')
            if (-not [string]::IsNullOrEmpty($harness)) { $setupArgs += @('--harness', $harness) }
            if (-not [string]::IsNullOrEmpty($Opts.UpdateCheck)) { $setupArgs += @('--update-check=' + $Opts.UpdateCheck) }
            if ($allowRoot) { $setupArgs += '--allow-root' }

            if (-not $yesFlag -and (Test-WebtileInteractive)) {
                foreach ($entry in $installedPaths) {
                    $previewArgs = @($setupArgs + '--dry-run')
                    if (-not [string]::IsNullOrEmpty($hooksOpt) -and (Test-WebtileSupportsHooks $entry.Path)) {
                        $previewArgs += ('--hooks=' + $hooksOpt)
                    }
                    Invoke-WebtileProcess $entry.Path $previewArgs $true | Out-Null
                }
                $applyAns = Read-Host 'Apply setup for all installed Webtile tools? [Y/n]'
                if ($applyAns -notin @('', 'y', 'Y', 'yes', 'YES', 'Yes')) {
                    Write-Output 'setup skipped; nothing changed in agent configs'
                    foreach ($entry in $installedPaths) {
                        $setupSummaries[$entry.Id] = [pscustomobject]@{
                            ProductId    = $entry.Id
                            SetupStatus  = 'skipped'
                            HarnessOrder = @()
                            HarnessState = @{}
                            Failures     = @()
                        }
                    }
                    if (-not $onSessionPath) {
                        $env:Path = $env:Path + ';' + $installDir
                    }
                    Write-WebtileSummaryTable $selected $installStatus $setupSummaries 0 '' @()
                    return
                }
                if ([string]::IsNullOrEmpty($hooksOpt)) {
                    $anyHooks = $false
                    foreach ($entry in $installedPaths) {
                        if (Test-WebtileSupportsHooks $entry.Path) { $anyHooks = $true; break }
                    }
                    if ($anyHooks) {
                        $hooksAns = Read-Host 'Wire silent agent hooks for products that support them? [y/N]'
                        if ($hooksAns -in @('y', 'Y', 'yes', 'YES', 'Yes')) {
                            $hooksOpt = 'on'
                        }
                        else {
                            $hooksOpt = 'off'
                        }
                    }
                }
                if ([string]::IsNullOrEmpty($Opts.UpdateCheck)) {
                    $ucAns = Read-Host 'Enable opt-in daily release checks? [y/N]'
                    if ($ucAns -in @('y', 'Y', 'yes', 'YES', 'Yes')) {
                        $setupArgs += '--update-check=on'
                    }
                    else {
                        $setupArgs += '--update-check=off'
                    }
                }
                $setupArgs += '--yes'
            }
            elseif ($yesFlag) {
                if ([string]::IsNullOrEmpty($Opts.UpdateCheck)) {
                    $setupArgs += '--update-check=off'
                }
                $setupArgs += '--yes'
            }

            foreach ($entry in $installedPaths) {
                $callArgs = @($setupArgs)
                if (-not [string]::IsNullOrEmpty($hooksOpt) -and (Test-WebtileSupportsHooks $entry.Path)) {
                    $callArgs += ('--hooks=' + $hooksOpt)
                }
                $procRes = Invoke-WebtileProcess $entry.Path $callArgs $true
                $setupSummaries[$entry.Id] = ConvertTo-WebtileSetupSummary $entry.Id $procRes.ExitCode $procRes.Stdout $procRes.Stderr
                if ($procRes.ExitCode -ne 0) {
                    $failedSetupProds += $entry.Id
                }
            }
        }

        if (-not $onSessionPath) {
            $env:Path = $env:Path + ';' + $installDir
        }
        if ($failedSetupProds.Count -gt 0) {
            Write-WebtileSummaryTable $selected $installStatus $setupSummaries 3 '' $failedSetupProds
            $ExitState.Code = 3
            return
        }
        Write-WebtileSummaryTable $selected $installStatus $setupSummaries 0 '' @()
    }

    $exitState = @{ Code = 0 }
    try {
        Invoke-WebtileInstall $exitState
    }
    catch [System.ArgumentException] {
        [Console]::Error.WriteLine('webtile-install: ' + (Remove-WebtileAnsi $_.Exception.Message))
        $exitState.Code = 2
    }
    catch {
        [Console]::Error.WriteLine('webtile-install: ' + (Remove-WebtileAnsi $_.Exception.Message))
        $exitState.Code = 1
    }

    $global:LASTEXITCODE = $exitState.Code
    if ($exitState.Code -ne 0) {
        if (-not [string]::IsNullOrEmpty($Opts.ScriptPath) -or -not (Test-WebtileInteractive)) {
            exit $exitState.Code
        }
    }
} @{
    List         = $List.IsPresent
    Products     = $Products
    All          = $All.IsPresent
    Uninstall    = $Uninstall
    Dir          = $Dir
    NoSetup      = $NoSetup.IsPresent
    Yes          = $Yes.IsPresent
    Harness      = $Harness
    Hooks        = $Hooks
    UpdateCheck  = $UpdateCheck
    DryRun       = $DryRun.IsPresent
    AllowRoot    = $AllowRoot.IsPresent
    NoModifyPath = $NoModifyPath.IsPresent
    InstallDir   = $InstallDir
    BaseUrl      = $BaseUrl
    Version      = $Version
    Force        = $Force.IsPresent
    Help         = $Help.IsPresent
    ScriptPath   = $PSCommandPath
}
