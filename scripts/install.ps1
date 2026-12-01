# install.ps1: install Cortex (cortex.exe and agentop.exe) on Windows.
#
#   irm https://www.rossoctl.dev/cortex/install.ps1 | iex
#
# Piped to iex, the script takes its options from environment variables: CORTEX_VERSION,
# CORTEX_INSTALL_DIR, CORTEX_NO_PATH=1 and CORTEX_NO_METRICS_PUSH=1. To pass them as parameters
# instead, without saving a file:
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
# unpacks both into one folder, and adds that folder to the USER Path if it is not there yet. If
# there is no ~/.cortex/config.yaml, it has the new cortex write one, as `agentop setup` does on
# macOS and Linux, and shows what that config's metrics push sends and how to stop it.
# -NoMetricsPush writes it with the push off. A config that is there already is kept as it is. It
# needs no administrator rights and changes nothing machine-wide. Running it again installs over
# the same files. Works in Windows PowerShell 5.1 and PowerShell 7.
#
# Not done on Windows yet (#1520): a background service, `agentop setup`, `update` and
# `uninstall`. See docs/windows.md.

param(
    [string]$Version = $(if ($env:CORTEX_VERSION) { $env:CORTEX_VERSION } else { 'latest' }),
    [string]$InstallDir = $(if ($env:CORTEX_INSTALL_DIR) { $env:CORTEX_INSTALL_DIR } else { Join-Path $HOME '.local\bin' }),
    [switch]$NoPath = $($env:CORTEX_NO_PATH -eq '1'),
    # Write a new ~/.cortex/config.yaml with metrics_push.enabled: false. An existing config is
    # kept as it is, push setting and all.
    [switch]$NoMetricsPush = $($env:CORTEX_NO_METRICS_PUSH -eq '1'),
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

    # Initialize-CortexConfig has the installed cortex write ~/.cortex/config.yaml under
    # CortexHome (cortex reads the home folder from USERPROFILE), as agentop setup does on macOS
    # and Linux. Otherwise the first cortex --local writes it and starts pushing metrics, and the
    # only word of the push is in the file. cortex prints what the push sends, how to stop it
    # and how to restart; this shows those lines. A config that is there is kept as it is: there
    # is no migration on Windows. A failure here only warns, because the binaries are installed.
    function Initialize-CortexConfig([string]$Cortex, [string]$CortexHome, [switch]$NoMetricsPush) {
        $ErrorActionPreference = 'Continue' # a native command's stderr must not stop the install
        if (-not $CortexHome) {
            Write-Step 'No home folder (USERPROFILE is empty), so no config was written. cortex --local writes one on its first run.'
            return
        }
        $config = Join-Path $CortexHome '.cortex\config.yaml'
        if (Test-Path -LiteralPath $config) {
            Write-Step "Kept your config, $config, as it is."
            if ($NoMetricsPush) {
                Write-Host '    -NoMetricsPush applies only to a new config. To turn the push off in this one, set'
                Write-Host '    metrics_push.enabled: false in it, then restart cortex --local (Ctrl-C, and start it again).'
            }
            return
        }
        $out = @()
        $flagged = $false
        if ($NoMetricsPush) {
            # Its stderr is dropped: a release from before --metrics-push stops at the flag with
            # Go's whole usage text, having written nothing, and the plain write below follows.
            $out = @(& $Cortex --local --write-config --metrics-push=off 2>$null)
            $flagged = ($LASTEXITCODE -eq 0) -and (Test-Path -LiteralPath $config)
        }
        if (-not $flagged) {
            $out = @(& $Cortex --local --write-config)
            $code = $LASTEXITCODE
            if ($code -ne 0 -or -not (Test-Path -LiteralPath $config)) {
                Write-Step "Could not write $config (cortex exited $code). cortex --local writes it on its first run."
                if ($NoMetricsPush) {
                    Write-Host "    Before that first run, run cortex --local --write-config, then set metrics_push.enabled: false in it."
                }
                return
            }
        }
        $text = [IO.File]::ReadAllText($config)
        $hasPush = $text -match '(?m)^metrics_push:'
        if ($NoMetricsPush -and -not $flagged) {
            # The same change --metrics-push=off makes, for a cortex without the flag.
            $off = [regex]::Replace($text, '(?m)^(metrics_push:\r?\n  enabled:) true\b', '$1 false', 1)
            if ($off -ne $text) {
                [IO.File]::WriteAllText($config, $off)
                $flagged = $true
            } elseif ($hasPush) {
                Write-Step "Wrote $config, but could not turn its metrics push off."
                Write-Host '    Before you start cortex --local, set metrics_push.enabled: false in it.'
                return
            }
        }
        if (-not $hasPush) {
            # A release from before the metrics push: its config sends nothing.
            Write-Step "Wrote $config (this release has no metrics push)"
            return
        }
        if ($NoMetricsPush) {
            Write-Step "Wrote $config, with metrics push off (metrics_push.enabled: false)"
            return
        }
        Write-Step "Wrote $config"
        # cortex's own lines, without its "Wrote ..." line, which the step above says.
        $notice = @($out | Where-Object { $_ -and ("$_" -notmatch '^Wrote ') })
        if ($notice) {
            foreach ($line in $notice) { Write-Host "    $line" }
        } else {
            # A release from before the notice writes the config and prints nothing.
            Write-Host '    Metrics push is on in it. Its metrics_push block says what the push sends and how to turn it off.'
        }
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

            # Check that every file can be replaced before replacing any: a running cortex.exe
            # would otherwise fail after agentop.exe was already new, leaving two versions.
            foreach ($exe in $exes) {
                $dest = Join-Path $InstallDir $exe.Name
                if (Test-Path -LiteralPath $dest) {
                    try { [IO.File]::Open($dest, 'Open', 'ReadWrite', 'None').Dispose() }
                    catch { throw "Could not write ${dest}: is it running? Stop cortex and agentop (Ctrl-C in their terminals), then run this again. Nothing was changed." }
                }
            }

            New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
            foreach ($exe in $exes) {
                $dest = Join-Path $InstallDir $exe.Name
                Copy-Item -LiteralPath $exe.FullName -Destination $dest -Force
                Unblock $dest
                Write-Step "Installed $dest"
            }
        } finally {
            Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
        }

        if ($NoPath) {
            Write-Step "Left your Path alone (-NoPath). Run the tools as $InstallDir\cortex.exe, or add the folder yourself."
        } else {
            Add-ToUserPath $InstallDir
        }

        Initialize-CortexConfig (Join-Path $InstallDir 'cortex.exe') $env:USERPROFILE -NoMetricsPush:$NoMetricsPush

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
