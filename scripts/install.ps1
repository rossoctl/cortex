# install.ps1: install Cortex (cortex.exe and agentop.exe) on Windows.
#
#   irm https://www.rossoctl.dev/cortex/install.ps1 | iex
#
# Piped to iex, the script takes its options from environment variables: CORTEX_VERSION,
# CORTEX_INSTALL_DIR and CORTEX_NO_PATH=1. To pass them as parameters instead, without saving a
# file:
#
#   & ([scriptblock]::Create((irm https://www.rossoctl.dev/cortex/install.ps1))) -Version v0.10.1
#
# A saved copy is blocked by PowerShell's default execution policy, so run it with:
#
#   powershell -ExecutionPolicy Bypass -File .\install.ps1 -Version v0.10.1 -InstallDir C:\tools\cortex -NoPath
#
# What it does: finds the release (the latest, or the one asked for), downloads the two Windows
# zips for this PC's architecture and checksums.txt, checks each zip's SHA-256 against
# checksums.txt and stops on any mismatch, removes the "downloaded from the internet" mark,
# unpacks both into one folder, and adds that folder to the USER Path if it is not there yet. It
# needs no administrator rights and changes nothing machine-wide. Running it again installs over
# the same files, while cortex or agentop is running too: a file in use is renamed aside
# (<name>.exe.old-<time>) and removed by a later run. Works in Windows PowerShell 5.1 and PowerShell 7.
#
# Not done on Windows yet (#1520): a background service, `agentop setup`, `update` and
# `uninstall`. See docs/windows.md.

param(
    [string]$Version = $(if ($env:CORTEX_VERSION) { $env:CORTEX_VERSION } else { 'latest' }),
    [string]$InstallDir = $(if ($env:CORTEX_INSTALL_DIR) { $env:CORTEX_INSTALL_DIR } else { Join-Path $HOME '.local\bin' }),
    [switch]$NoPath = $($env:CORTEX_NO_PATH -eq '1'),
    [string]$Repo = 'rossoctl/cortex',
    # Where the release's files are, if not GitHub: a mirror that keeps the release layout
    # (<BaseUrl>/<file>). The checksums are then read from the mirror too.
    [string]$BaseUrl = $env:CORTEX_BASE_URL
)

# Everything runs in a child scope: piped to iex, the script runs in the user's own session, and
# its preferences ($ErrorActionPreference = 'Stop') and helper functions would outlive it there.
# (The parameters do not: iex binds them in a scope of their own.)
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # Windows PowerShell 5.1 downloads far slower with a progress bar

    function Write-Step([string]$Message) { Write-Host "==> $Message" }

    function Get-CortexArch {
        # PROCESSOR_ARCHITEW6432 is set when a 32-bit PowerShell runs on a 64-bit Windows.
        $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
        switch ($arch) {
            'AMD64' { return 'amd64' }
            'ARM64' { return 'arm64' }
            default { throw "Cortex has Windows builds for amd64 and arm64 only; this PC is '$arch'." }
        }
    }

    function Resolve-CortexVersion([string]$Version, [string]$Repo) {
        if ($Version -and $Version -ne 'latest') {
            if ($Version -notmatch '^v') { $Version = "v$Version" }
            return $Version
        }
        return Get-LatestTag $Repo
    }

    # Get-LatestTag reads the latest release's tag from the github.com/<repo>/releases/latest
    # redirect first: GitHub's API allows 60 requests an hour per IP address without a token, and
    # everyone behind one NAT or VPN shares them. The API is the fallback.
    # -RedirectOnly skips the fallback, so a test can prove the redirect works.
    function Get-LatestTag([string]$Repo, [switch]$RedirectOnly) {
        try {
            $req = [Net.HttpWebRequest]::Create("https://github.com/$Repo/releases/latest")
            $req.AllowAutoRedirect = $false
            $req.Method = 'HEAD'
            $req.UserAgent = 'cortex-install-ps1'
            $resp = $req.GetResponse()
            try { $loc = $resp.Headers['Location'] } finally { $resp.Close() }
            if ($loc -match ('^https://github\.com/' + [regex]::Escape($Repo) + '/releases/tag/(v[0-9][^/?#]*)$')) {
                return $Matches[1]
            }
        } catch { } # fall through to the API
        if ($RedirectOnly) { throw "The releases/latest redirect of $Repo gave no release tag." }
        try {
            $release = Invoke-RestMethod -UseBasicParsing -Headers @{ 'User-Agent' = 'cortex-install-ps1' } `
                -Uri "https://api.github.com/repos/$Repo/releases/latest"
        } catch {
            $detail = "$($_.Exception.Message) $($_.ErrorDetails.Message)"
            if ($detail -match 'rate limit') {
                throw ("Could not find the latest release: GitHub's API limit for your network is used up. " +
                    "Wait an hour, or name the version: -Version v0.10.1, or `$env:CORTEX_VERSION = 'v0.10.1' before the one-liner.")
            }
            throw "Could not find the latest release of ${Repo}: $($_.Exception.Message)"
        }
        if (-not $release.tag_name) { throw "Could not find the latest release of $Repo." }
        return $release.tag_name
    }

    function Get-ExpectedHash([string]$ChecksumsFile, [string]$Name) {
        foreach ($line in Get-Content -LiteralPath $ChecksumsFile) {
            $parts = $line.Trim() -split '\s+', 2
            # A line is "<sha256>  ./<name>": sha256sum's format, with an optional "./" and the
            # optional "*" of binary mode before the name.
            if ($parts.Count -eq 2) {
                $file = $parts[1].TrimStart('*')
                if ($file.StartsWith('./')) { $file = $file.Substring(2) }
                if ($file -eq $Name) { return $parts[0].ToLowerInvariant() }
            }
        }
        throw "checksums.txt has no line for ${Name}: stopping. Nothing was installed."
    }

    # The file helpers use .NET and the file system provider directly, not Get-FileHash,
    # Expand-Archive or Unblock-File: those live in modules that a PowerShell started from another
    # shell (its PSModulePath inherited) can fail to load.

    function Get-Sha256([string]$File) {
        $sha = [Security.Cryptography.SHA256]::Create()
        $stream = [IO.File]::OpenRead($File)
        try { $bytes = $sha.ComputeHash($stream) } finally { $stream.Dispose(); $sha.Dispose() }
        return -join ($bytes | ForEach-Object { $_.ToString('x2') })
    }

    function Expand-Zip([string]$Zip, [string]$Dest) {
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        New-Item -ItemType Directory -Force -Path $Dest | Out-Null
        $archive = [IO.Compression.ZipFile]::OpenRead($Zip)
        try {
            $root = [IO.Path]::GetFullPath($Dest).TrimEnd('\') + '\'
            foreach ($entry in $archive.Entries) {
                if (-not $entry.Name) { continue } # a directory entry
                $target = [IO.Path]::GetFullPath((Join-Path $Dest $entry.FullName))
                if (-not $target.StartsWith($root, [StringComparison]::OrdinalIgnoreCase)) {
                    throw "The zip $Zip has an entry outside its folder ($($entry.FullName)): nothing was installed."
                }
                New-Item -ItemType Directory -Force -Path (Split-Path $target) | Out-Null
                [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, $target, $true)
            }
        } finally { $archive.Dispose() }
    }

    # Unblock removes the "downloaded from the internet" mark: the Zone.Identifier stream.
    function Unblock([string]$File) {
        Remove-Item -LiteralPath $File -Stream Zone.Identifier -ErrorAction SilentlyContinue
    }

    function Test-PathHasDir([string]$PathValue, [string]$Dir) {
        $want = $Dir.TrimEnd('\')
        foreach ($entry in ($PathValue -split ';')) {
            if ($entry -and ($entry.TrimEnd('\') -ieq $want)) { return $true }
        }
        return $false
    }

    # Add-ToUserPath appends Dir to the user Path in the registry (HKCU\Environment, or the key
    # named for a test). It reads and writes the raw value, so entries such as
    # %USERPROFILE%\AppData\Local\Microsoft\WindowsApps or %JAVA_HOME%\bin keep following their
    # variables: [Environment]::GetEnvironmentVariable expands them, and writing that back would
    # turn every entry into a fixed path. The value is written as REG_EXPAND_SZ, as Windows keeps
    # it.
    function Add-ToUserPath([string]$Dir, [string]$KeyPath = 'Environment', [switch]$NoBroadcast) {
        $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($KeyPath)
        try {
            $raw = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            if ((Test-PathHasDir $raw $Dir) -or (Test-PathHasDir ([Environment]::ExpandEnvironmentVariables($raw)) $Dir)) {
                Write-Step "$Dir is already on your user Path."
                $changed = $false
            } else {
                $new = if ($raw.TrimEnd(';')) { $raw.TrimEnd(';') + ';' + $Dir } else { $Dir }
                $key.SetValue('Path', $new, [Microsoft.Win32.RegistryValueKind]::ExpandString)
                Write-Step "Added $Dir to your user Path."
                $changed = $true
            }
        } finally { $key.Dispose() }
        if ($changed -and -not $NoBroadcast) {
            # A direct registry write tells no one. Setting and clearing a user variable through
            # .NET broadcasts the change, so terminals started from Explorer see the new Path.
            [Environment]::SetEnvironmentVariable('CORTEX_INSTALL_PATH_CHANGED', '1', 'User')
            [Environment]::SetEnvironmentVariable('CORTEX_INSTALL_PATH_CHANGED', $null, 'User')
        }
        if (-not $NoBroadcast -and -not (Test-PathHasDir $env:Path $Dir)) { $env:Path = $env:Path.TrimEnd(';') + ';' + $Dir }
    }

    # Test-Writable reports whether File can be opened for writing with no one else sharing it:
    # whether Copy-Item could replace it in place.
    function Test-Writable([string]$File) {
        try { [IO.File]::Open($File, 'Open', 'ReadWrite', 'None').Dispose(); return $true } catch { return $false }
    }

    # Remove-OldCopy deletes the copies Install-Executable set aside on an earlier run
    # (<name>.exe.old-<time>) that nothing runs any more. One still in use stays, for the next run.
    function Remove-OldCopy([string]$Dir) {
        if (-not (Test-Path -LiteralPath $Dir)) { return }
        foreach ($old in @(Get-ChildItem -LiteralPath $Dir -File -Filter '*.exe.old-*')) {
            try { Remove-Item -LiteralPath $old.FullName -Force -ErrorAction Stop } catch { }
        }
    }

    # Install-Executable copies each staged exe into Dir and returns the names of those that were
    # in use. Windows will not write over a running program, but it does rename one: so a target
    # that is in use, such as an agentop.exe that an `agentop exec` session runs, is renamed aside to
    # <name>.old-<time> first, and the new file takes its name. What runs keeps running from the old
    # copy; the next start gets the new one; a later install removes the old copy. Every target is
    # checked, and the busy ones renamed, before any is written: a target that cannot be renamed
    # either (another program holds it open without sharing it) stops the install with the renames
    # undone, so nothing is half replaced.
    function Install-Executable([IO.FileInfo[]]$Exe, [string]$Dir) {
        New-Item -ItemType Directory -Force -Path $Dir | Out-Null
        $stamp = Get-Date -Format 'yyyyMMddHHmmssfff'
        $moved = @()
        try {
            foreach ($e in $Exe) {
                $dest = Join-Path $Dir $e.Name
                if ((Test-Path -LiteralPath $dest) -and -not (Test-Writable $dest)) {
                    $aside = "$dest.old-$stamp"
                    try { [IO.File]::Move($dest, $aside) }
                    catch { throw "Could not write ${dest}, and could not rename it aside: another program holds it open (an antivirus scan, say). Close that program, or stop cortex and agentop (Ctrl-C in their terminals), then run this again. Nothing was changed." }
                    $moved += [pscustomobject]@{ Dest = $dest; Aside = $aside; Name = $e.Name }
                }
            }
        } catch {
            foreach ($m in $moved) { try { [IO.File]::Move($m.Aside, $m.Dest) } catch { } }
            throw
        }
        try {
            foreach ($e in $Exe) {
                $dest = Join-Path $Dir $e.Name
                Copy-Item -LiteralPath $e.FullName -Destination $dest -Force
                Unblock $dest
                Write-Step "Installed $dest"
            }
        } catch {
            # A copy that fails (a full disk) must not leave a name with no program behind it.
            foreach ($m in $moved) {
                if (-not (Test-Path -LiteralPath $m.Dest)) { try { [IO.File]::Move($m.Aside, $m.Dest) } catch { } }
            }
            throw
        }
        return @($moved | ForEach-Object { $_.Name })
    }

    function Install-Cortex {
        # TLS 1.2 for GitHub, which Windows PowerShell 5.1 does not always enable by default.
        try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch { }

        # A relative folder ("tools") would be added to Path as is, and resolve against wherever a
        # later shell starts.
        $InstallDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($InstallDir)

        $arch = Get-CortexArch
        $tag = Resolve-CortexVersion $Version $Repo
        Write-Step "Installing Cortex $tag (windows/$arch) into $InstallDir"

        $base = if ($BaseUrl) { $BaseUrl.TrimEnd('/') } else { "https://github.com/$Repo/releases/download/$tag" }
        $work = Join-Path ([IO.Path]::GetTempPath()) ("cortex-install-" + [Guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $work | Out-Null
        try {
            $sums = Join-Path $work 'checksums.txt'
            Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $sums

            $zips = foreach ($tool in 'agentop', 'cortex') {
                $name = "${tool}_${tag}_windows_${arch}.zip"
                $zip = Join-Path $work $name
                Write-Step "Downloading $name"
                Invoke-WebRequest -UseBasicParsing -Uri "$base/$name" -OutFile $zip
                $want = Get-ExpectedHash $sums $name
                $got = Get-Sha256 $zip
                if ($got -ne $want) {
                    throw "SHA-256 mismatch for ${name}: checksums.txt says $want, the download is $got. Nothing was installed."
                }
                Write-Step "Checked $name against checksums.txt"
                # The binaries are not signed yet, and a downloaded zip passes its "from the internet"
                # mark on to what it holds, so SmartScreen could block them.
                Unblock $zip
                $zip
            }

            # Unpack both first, so a bad zip changes nothing in the install folder.
            $stage = Join-Path $work 'stage'
            foreach ($zip in $zips) { Expand-Zip $zip $stage }
            $exes = @(Get-ChildItem -LiteralPath $stage -Recurse -Filter '*.exe')
            foreach ($want in 'agentop.exe', 'cortex.exe') {
                if (-not ($exes | Where-Object Name -eq $want)) { throw "The release has no ${want}: nothing was installed." }
            }

            Remove-OldCopy $InstallDir
            $inUse = @(Install-Executable $exes $InstallDir)
        } finally {
            Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
        }

        if ($NoPath) {
            Write-Step "Left your Path alone (-NoPath). Run the tools as $InstallDir\cortex.exe, or add the folder yourself."
        } else {
            Add-ToUserPath $InstallDir
        }

        if ($inUse -contains 'cortex.exe') {
            Write-Step 'cortex.exe was running: the proxy that runs now is still the old version. Restart it to use the new one: Ctrl-C in its terminal, then cortex --local.'
        }
        if ($inUse -contains 'agentop.exe') {
            Write-Step 'agentop.exe was in use (an agentop exec session or agentop observe): those keep the old version until they exit; new ones use the new version.'
        }
        if ($inUse) {
            Write-Step 'The old copies (*.exe.old-*) are removed by the next install, once nothing uses them.'
        }

        Write-Host ''
        Write-Host 'Next steps:'
        Write-Host '  1. Open a NEW terminal (one that is already open keeps the old Path).'
        Write-Host '  2. Run the proxy:          cortex --local'
        Write-Host '  3. In a second terminal:   agentop observe'
        Write-Host '  4. Connect Claude Code:    agentop configure claude-code enable'
        Write-Host '     (or one session only:   agentop exec -- claude)'
        Write-Host 'Guide: https://github.com/rossoctl/cortex/blob/main/docs/windows.md'
    }

    Install-Cortex
}
