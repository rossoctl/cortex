# install_test.ps1: tests of install.ps1, for CI on Windows and for a local check.
#
#   powershell -NoProfile -File scripts\install_test.ps1 [-Version v0.10.1] [-Offline]
#   pwsh       -NoProfile -File scripts\install_test.ps1 [-Version v0.10.1] [-Offline]
#
# Everything is installed into temporary folders with -NoPath, so the user Path and the real
# profile are never touched. USERPROFILE points at a temporary folder too, so the config the
# installer has cortex write lands there, not in your ~/.cortex. It downloads one release's
# Windows files from GitHub once, into a local mirror, and runs the installer against that mirror
# (file://) where Windows PowerShell can; PowerShell 7's web cmdlets do not read file:// URLs, so
# there it installs from GitHub directly. -Offline runs only the checks that need no network.

param([string]$Version = 'v0.10.1', [switch]$Offline)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$script = Join-Path $PSScriptRoot 'install.ps1'
$root = Join-Path ([IO.Path]::GetTempPath()) ("install-ps1-test-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $root | Out-Null
$failures = 0
# cortex.exe, which the installer runs, takes the home folder from USERPROFILE.
$realProfile = $env:USERPROFILE
$testHome = Join-Path $root 'home'
New-Item -ItemType Directory -Path $testHome | Out-Null
$env:USERPROFILE = $testHome

function Check([string]$Name, [scriptblock]$Body) {
    try {
        & $Body
        Write-Host "ok   $Name"
    } catch {
        $script:failures++
        Write-Host "FAIL $Name : $($_.Exception.Message)"
    }
}

# Import-InstallFunction defines install.ps1's named functions here, from its AST, without
# running the script.
function Import-InstallFunction([string[]]$Names) {
    $ast = [Management.Automation.Language.Parser]::ParseFile($script, [ref]$null, [ref]$null)
    foreach ($name in $Names) {
        $fn = $ast.FindAll({ $args[0] -is [Management.Automation.Language.FunctionDefinitionAst] -and $args[0].Name -eq $name }, $true)
        . ([scriptblock]::Create($fn[0].Extent.Text))
    }
}

# Get-UserPathRaw is the user Path as the registry holds it, %VAR% references unexpanded.
function Get-UserPathRaw {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    try { return [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames) }
    finally { $key.Dispose() }
}

# Assert-PathUnchanged runs an install that was asked not to touch Path, and checks it did not.
function Assert-PathUnchanged([scriptblock]$Install) {
    $before = Get-UserPathRaw
    & $Install
    if ((Get-UserPathRaw) -ne $before) { throw 'the install changed the user Path although it was told not to' }
}

function Assert-Installed([string]$Dir) {
    foreach ($exe in 'agentop.exe', 'cortex.exe') {
        $f = Join-Path $Dir $exe
        if (-not (Test-Path -LiteralPath $f)) { throw "$f is missing" }
        if (Get-Item -LiteralPath $f -Stream * | Where-Object Stream -eq 'Zone.Identifier') { throw "$f still has the downloaded mark" }
    }
    $v = & (Join-Path $Dir 'cortex.exe') --version
    if ("$v" -notmatch [regex]::Escape($Version)) { throw "cortex --version printed '$v', want $Version" }
    $config = Join-Path $testHome '.cortex\config.yaml'
    if (-not (Test-Path -LiteralPath $config)) { throw "the install wrote no $config" }
}

# New-FakeCortex writes a cortex.cmd that records each run's arguments, writes a config the way
# --write-config does (under USERPROFILE, with the push on, or off for --metrics-push=off), prints
# a push notice line only when the push is on, an events notice line either way (the built-in
# config turns events on regardless of --metrics-push, the same as printLocalConfigNotice), and
# exits with Code. -Old is a release from before --metrics-push: it rejects the flag with exit 2
# and writes nothing, and predates the notice entirely -- neither line prints. -NoPush writes a
# config with no metrics_push block, as a release from before the push does.
function New-FakeCortex([string]$Dir, [int]$Code = 0, [switch]$Old, [switch]$NoPush) {
    New-Item -ItemType Directory -Force -Path $Dir | Out-Null
    $fake = Join-Path $Dir 'cortex.cmd'
    $cfg = '"%USERPROFILE%\.cortex\config.yaml"'
    # cmd splits arguments at '=' too: --metrics-push=off is %3 and %4.
    $pushOffArg = "`"%3 %4`"==`"--metrics-push off`""
    $push = if ($NoPush) { "echo mode: proxy-sidecar> $cfg`r`n" } else {
        "echo metrics_push:> $cfg`r`n" +
        "if $pushOffArg (echo   enabled: false>> $cfg) else (echo   enabled: true>> $cfg)`r`n" +
        "echo   url: https://collector.example.test/cortex>> $cfg`r`n"
    }
    $notice = if ($Old) { '' } else {
        "echo Wrote %USERPROFILE%\.cortex\config.yaml.`r`n" +
        $(if ($NoPush) { '' } else { "if not $pushOffArg echo FAKE NOTICE LINE`r`n" }) +
        "echo FAKE EVENTS LINE`r`n"
    }
    $body = "@echo off`r`n" +
        "echo %*>> `"%~dp0args.txt`"`r`n" +
        "if not `"$Code`"==`"0`" exit /b $Code`r`n" +
        $(if ($Old) { "if `"%3`"==`"--metrics-push`" (echo flag provided but not defined: -metrics-push 1>&2 & exit /b 2)`r`n" } else { '' }) +
        "mkdir `"%USERPROFILE%\.cortex`" 2>nul`r`n" +
        $push +
        $notice
    [IO.File]::WriteAllText($fake, $body)
    return $fake
}

# Invoke-ConfigStep runs Initialize-CortexConfig against a fresh home folder (or the one given)
# and returns what it printed, and the arguments the fake cortex got ('' when it was not run).
function Invoke-ConfigStep([string]$Fake, [string]$HomeDir, [switch]$NoMetricsPush) {
    $argsFile = Join-Path (Split-Path $Fake) 'args.txt'
    Remove-Item -LiteralPath $argsFile -ErrorAction SilentlyContinue
    $saved = $env:USERPROFILE
    $env:USERPROFILE = $HomeDir
    try { $printed = Initialize-CortexConfig $Fake $HomeDir -NoMetricsPush:$NoMetricsPush 6>&1 | Out-String }
    finally { $env:USERPROFILE = $saved }
    # One line per run, joined with ' | '.
    $got = if (Test-Path -LiteralPath $argsFile) { (@(Get-Content -LiteralPath $argsFile) | ForEach-Object { $_.Trim() }) -join ' | ' } else { '' }
    $config = Join-Path $HomeDir '.cortex\config.yaml'
    $text = if (Test-Path -LiteralPath $config) { [IO.File]::ReadAllText($config) } else { $null }
    return @{ Printed = $printed; Args = $got; Config = $text }
}

try {
    $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    $arch = @{ 'AMD64' = 'amd64'; 'ARM64' = 'arm64' }[$arch]
    $mirrorOK = $PSVersionTable.PSVersion.Major -le 5

    Check 'Test-PathHasDir matches a folder on Path, case and trailing \ aside' {
        . Import-InstallFunction 'Test-PathHasDir'
        $cases = @(
            @('C:\a;C:\Users\me\.local\bin;C:\b', 'C:\Users\me\.local\bin', $true),
            @('C:\a;c:\users\ME\.local\bin\;C:\b', 'C:\Users\me\.local\bin', $true),
            @('C:\a;C:\Users\me\.local\bin2', 'C:\Users\me\.local\bin', $false),
            @('', 'C:\x', $false),
            @(';;C:\x;', 'C:\x\', $true)
        )
        foreach ($c in $cases) {
            if ((Test-PathHasDir $c[0] $c[1]) -ne $c[2]) { throw "Test-PathHasDir('$($c[0])', '$($c[1])') is not $($c[2])" }
        }
    }

    # The install's file step, on staged files. A running program is held the way Windows holds
    # one: writes refused, a rename allowed (FileShare Read and Delete).
    $exeFunctions = 'Write-Step', 'Unblock', 'Test-Writable', 'Remove-OldCopy', 'Write-KeptCopy', 'Install-Executable'
    function New-ExeSet([string]$Dir, [string]$Text) {
        New-Item -ItemType Directory -Force -Path $Dir | Out-Null
        foreach ($n in 'agentop.exe', 'cortex.exe') { [IO.File]::WriteAllText((Join-Path $Dir $n), "$Text $n") }
        return @(Get-ChildItem -LiteralPath $Dir -Filter '*.exe')
    }

    Check 'replaces an exe that is running by renaming it aside, and a later run removes the old copy' {
        . Import-InstallFunction $exeFunctions
        $dir = Join-Path $root 'busy'
        New-ExeSet $dir 'old' | Out-Null
        $new = New-ExeSet (Join-Path $root 'busy-stage') 'new'
        $running = [IO.File]::Open((Join-Path $dir 'agentop.exe'), 'Open', 'Read', 'Read, Delete')
        try {
            $inUse = @(Install-Executable $new $dir 6>$null)
            if (($inUse -join ',') -ne 'agentop.exe') { throw "in use: '$($inUse -join ',')', want agentop.exe" }
            foreach ($n in 'agentop.exe', 'cortex.exe') {
                $got = [IO.File]::ReadAllText((Join-Path $dir $n))
                if ($got -ne "new $n") { throw "$n holds '$got' after the install" }
            }
            $aside = @(Get-ChildItem -LiteralPath $dir -Filter 'agentop.exe.old-*')
            if ($aside.Count -ne 1) { throw "$($aside.Count) old copies of agentop.exe, want 1" }
            $buf = New-Object byte[] 64
            $n = $running.Read($buf, 0, 64)
            if ([Text.Encoding]::UTF8.GetString($buf, 0, $n) -ne 'old agentop.exe') { throw 'the running program no longer reads its own file' }
        } finally { $running.Dispose() }
        Remove-OldCopy $dir | Out-Null
        if (@(Get-ChildItem -LiteralPath $dir -Filter '*.old-*').Count) { throw 'the old copy was left after it was released' }
    }

    Check 'replaces a program that is really running, which goes on running' {
        . Import-InstallFunction $exeFunctions
        $dir = Join-Path $root 'real'
        New-ExeSet $dir 'old' | Out-Null
        $new = New-ExeSet (Join-Path $root 'real-stage') 'new'
        # A real program under the target's name: ping, which waits out its count. Windows holds a
        # running image's file from the moment the process exists, so no wait is needed.
        Copy-Item "$env:SystemRoot\System32\PING.EXE" (Join-Path $dir 'agentop.exe') -Force
        $p = Start-Process -FilePath (Join-Path $dir 'agentop.exe') -ArgumentList '-n', '60', '127.0.0.1' -WindowStyle Hidden -PassThru
        try {
            if (Test-Writable (Join-Path $dir 'agentop.exe')) { throw 'a running program could be written: the check proves nothing here' }
            $inUse = @(Install-Executable $new $dir 6>$null)
            if (($inUse -join ',') -ne 'agentop.exe') { throw "in use: '$($inUse -join ',')', want agentop.exe" }
            if ([IO.File]::ReadAllText((Join-Path $dir 'agentop.exe')) -ne 'new agentop.exe') { throw 'agentop.exe was not replaced' }
            if ($p.HasExited) { throw 'the running program stopped' }
            Remove-OldCopy $dir | Out-Null
            if (@(Get-ChildItem -LiteralPath $dir -Filter 'agentop.exe.old-*').Count -ne 1) { throw 'the old copy of a running program was deleted, or never made' }
        } finally {
            if (-not $p.HasExited) { $p.Kill() }
            $p.WaitForExit()
        }
        Remove-OldCopy $dir | Out-Null
        if (@(Get-ChildItem -LiteralPath $dir -Filter '*.old-*').Count) { throw 'the old copy was left after the program exited' }
    }

    Check 'a new file that cannot be written changes nothing' {
        . Import-InstallFunction $exeFunctions
        $dir = Join-Path $root 'nocopy'
        New-ExeSet $dir 'old' | Out-Null
        $new = New-ExeSet (Join-Path $root 'nocopy-stage') 'new'
        # cortex.exe's new file cannot be read (as on a full disk, its copy fails), after agentop's.
        $unreadable = [IO.File]::Open((Join-Path $root 'nocopy-stage\cortex.exe'), 'Open', 'Read', 'None')
        $stopped = $false
        try { Install-Executable $new $dir 6>$null | Out-Null } catch { $stopped = $true } finally { $unreadable.Dispose() }
        if (-not $stopped) { throw 'it went on past a new file it could not write' }
        foreach ($n in 'agentop.exe', 'cortex.exe') {
            $got = [IO.File]::ReadAllText((Join-Path $dir $n))
            if ($got -ne "old $n") { throw "$n holds '$got', want it unchanged: the two would differ in version" }
        }
        $left = @(Get-ChildItem -LiteralPath $dir -File | Where-Object Name -notin 'agentop.exe', 'cortex.exe')
        if ($left) { throw "it left $($left.Name -join ', ')" }
    }

    Check 'cleans up only its own copies, in a folder other tools share' {
        . Import-InstallFunction $exeFunctions
        $dir = Join-Path $root 'shared'
        New-Item -ItemType Directory -Force -Path $dir | Out-Null
        $ours = 'agentop.exe.old-20260101000000000', 'cortex.exe.new-20260101000000000'
        $theirs = 'python.exe.old-backup', 'uv.exe.old-1', 'mytool.exe.old-20260101000000000', 'agentop.exe.old-keep', 'cortex.exe.old-2026'
        foreach ($n in $ours + $theirs) { [IO.File]::WriteAllText((Join-Path $dir $n), 'x') }
        Remove-OldCopy $dir | Out-Null
        foreach ($n in $ours) { if (Test-Path -LiteralPath (Join-Path $dir $n)) { throw "$n was left" } }
        foreach ($n in $theirs) { if (-not (Test-Path -LiteralPath (Join-Path $dir $n))) { throw "$n, not the installer's, was deleted" } }
    }

    Check 'keeps an old copy that is still in use' {
        . Import-InstallFunction $exeFunctions
        $dir = Join-Path $root 'kept'
        New-ExeSet $dir 'x' | Out-Null
        $old = Join-Path $dir 'agentop.exe.old-20260101000000000'
        [IO.File]::WriteAllText($old, 'old')
        $free = Join-Path $dir 'cortex.exe.old-20260101000000000'
        [IO.File]::WriteAllText($free, 'old')
        $held = [IO.File]::Open($old, 'Open', 'Read', 'Read') # held: it cannot be deleted
        try { $kept = @(Remove-OldCopy $dir) } finally { $held.Dispose() }
        if (-not (Test-Path -LiteralPath $old)) { throw 'an old copy still in use was deleted' }
        # The install names what stays from this list, so it holds the copy that stayed and not the
        # one that was deleted (a target found in use whose copy cleanup then removed).
        if (($kept -join ',') -ne 'agentop.exe.old-20260101000000000') { throw "kept: '$($kept -join ',')', want only the copy still in use" }
        Remove-OldCopy $dir | Out-Null
    }

    # From #2206's review: agentop running through two installs. The second finds its target (the
    # first install's new file) free, so nothing is in use, but the first install's old copy is
    # still held and stays. The note must name it.
    Check 'names an old copy kept from an earlier install, when nothing is in use now' {
        . Import-InstallFunction $exeFunctions
        $dir = Join-Path $root 'twice'
        New-ExeSet $dir 'v1' | Out-Null
        # A real running image, as in the check above: it can be renamed, not deleted.
        Copy-Item "$env:SystemRoot\System32\PING.EXE" (Join-Path $dir 'agentop.exe') -Force
        $p = Start-Process -FilePath (Join-Path $dir 'agentop.exe') -ArgumentList '-n', '60', '127.0.0.1' -WindowStyle Hidden -PassThru
        try {
            $first = @(Install-Executable (New-ExeSet (Join-Path $root 'twice-stage1') 'v2') $dir 6>$null)
            if (($first -join ',') -ne 'agentop.exe') { throw "first install, in use: '$($first -join ',')', want agentop.exe" }
            Remove-OldCopy $dir | Out-Null
            $second = @(Install-Executable (New-ExeSet (Join-Path $root 'twice-stage2') 'v3') $dir 6>$null)
            if ($second.Count) { throw "second install, in use: '$($second -join ',')', want none" }
            $kept = @(Remove-OldCopy $dir)
            $printed = Write-KeptCopy $dir $kept 6>&1 | Out-String
            $held = @(Get-ChildItem -LiteralPath $dir -Filter 'agentop.exe.old-*')
            if ($held.Count -ne 1) { throw "$($held.Count) old copies of agentop.exe, want the one still running" }
            if ($printed -notmatch [regex]::Escape($held[0].Name)) { throw "the note does not name $($held[0].Name): '$printed'" }
        } finally {
            if (-not $p.HasExited) { $p.Kill() }
            $p.WaitForExit()
        }
        Remove-OldCopy $dir | Out-Null
        if ((Write-KeptCopy $dir @() 6>&1 | Out-String).Trim()) { throw 'a note with nothing kept' }
    }

    Check 'a target that cannot be renamed either stops the install, with nothing changed' {
        . Import-InstallFunction $exeFunctions
        $dir = Join-Path $root 'stuck'
        New-ExeSet $dir 'old' | Out-Null
        $new = New-ExeSet (Join-Path $root 'stuck-stage') 'new'
        $running = [IO.File]::Open((Join-Path $dir 'agentop.exe'), 'Open', 'Read', 'Read, Delete') # renamed first
        $held = [IO.File]::Open((Join-Path $dir 'cortex.exe'), 'Open', 'Read', 'Read') # no rename
        $stopped = $false
        try {
            Install-Executable $new $dir 6>$null | Out-Null
        } catch {
            if ($_.Exception.Message -notmatch 'does not let it be renamed') { throw "stopped for another reason: $($_.Exception.Message)" }
            $stopped = $true
        } finally { $running.Dispose(); $held.Dispose() }
        if (-not $stopped) { throw 'it went on past a file it could neither write nor rename' }
        foreach ($n in 'agentop.exe', 'cortex.exe') {
            $got = [IO.File]::ReadAllText((Join-Path $dir $n))
            if ($got -ne "old $n") { throw "$n holds '$got', want it unchanged" }
        }
        if (@(Get-ChildItem -LiteralPath $dir -Filter '*.old-*').Count) { throw 'a rename was left behind' }
    }

    Check 'writes a new config with cortex, and shows its metrics push notice' {
        . Import-InstallFunction 'Write-Step', 'Initialize-CortexConfig'
        $fake = New-FakeCortex (Join-Path $root 'fake-on')
        $h = Join-Path $root 'home-on'
        $r = Invoke-ConfigStep $fake $h
        if ($r.Args -ne '--local --write-config') { throw "cortex was run with '$($r.Args)', want '--local --write-config'" }
        if (-not (Test-Path -LiteralPath (Join-Path $h '.cortex\config.yaml'))) { throw 'no config was written' }
        if ($r.Printed -notmatch 'FAKE NOTICE LINE') { throw "cortex's push notice was not shown: $($r.Printed)" }
        if ($r.Printed -notmatch 'FAKE EVENTS LINE') { throw "cortex's events notice was not shown: $($r.Printed)" }
        if ($r.Printed -match '(?m)^\s+Wrote ') { throw "cortex's Wrote line was shown as well as the step's: $($r.Printed)" }
    }

    Check '-NoMetricsPush writes the new config with the push off, but still shows the events notice' {
        . Import-InstallFunction 'Write-Step', 'Initialize-CortexConfig'
        $fake = New-FakeCortex (Join-Path $root 'fake-off')
        $r = Invoke-ConfigStep $fake (Join-Path $root 'home-off') -NoMetricsPush
        if ($r.Args -ne '--local --write-config --metrics-push=off') { throw "cortex was run with '$($r.Args)'" }
        if ($r.Config -notmatch '(?m)^  enabled: false') { throw "the config does not have the push off: $($r.Config)" }
        if ($r.Printed -notmatch 'with metrics push off') { throw "it did not say the push is off: $($r.Printed)" }
        if ($r.Printed -match 'FAKE NOTICE LINE') { throw "it showed the push-on notice for a push-off config: $($r.Printed)" }
        if ($r.Printed -notmatch 'FAKE EVENTS LINE') { throw "it dropped cortex's events notice for a push-off config: $($r.Printed)" }
    }

    Check '-NoMetricsPush with a release from before --metrics-push still writes the push off' {
        . Import-InstallFunction 'Write-Step', 'Initialize-CortexConfig'
        $fake = New-FakeCortex (Join-Path $root 'fake-oldflag') -Old
        $r = Invoke-ConfigStep $fake (Join-Path $root 'home-oldflag') -NoMetricsPush
        if ($r.Args -ne '--local --write-config --metrics-push=off | --local --write-config') { throw "cortex was run with '$($r.Args)'" }
        if ($r.Config -notmatch '(?m)^metrics_push:\r?\n  enabled: false\r?\n') { throw "the config does not have the push off: $($r.Config)" }
        if ($r.Printed -match 'flag provided') { throw "cortex's flag error was shown: $($r.Printed)" }
        if ($r.Printed -notmatch 'with metrics push off') { throw "it did not say the push is off: $($r.Printed)" }
    }

    Check 'a release from before the metrics push is said to have none' {
        . Import-InstallFunction 'Write-Step', 'Initialize-CortexConfig'
        $fake = New-FakeCortex (Join-Path $root 'fake-nopush') -Old -NoPush
        foreach ($off in $false, $true) {
            $r = Invoke-ConfigStep $fake (Join-Path $root "home-nopush-$off") -NoMetricsPush:$off
            if ($r.Printed -notmatch 'this release has no metrics push') { throw "NoMetricsPush=${off}: $($r.Printed)" }
            if ($r.Printed -match 'metrics_push block') { throw "NoMetricsPush=${off} names a block the config does not have: $($r.Printed)" }
        }
    }

    Check 'keeps an existing config as it is, and says -NoMetricsPush did not apply' {
        . Import-InstallFunction 'Write-Step', 'Initialize-CortexConfig'
        $fake = New-FakeCortex (Join-Path $root 'fake-kept')
        $h = Join-Path $root 'home-kept'
        New-Item -ItemType Directory -Force -Path (Join-Path $h '.cortex') | Out-Null
        $config = Join-Path $h '.cortex\config.yaml'
        [IO.File]::WriteAllText($config, "metrics_push:`n  enabled: true`n")
        $r = Invoke-ConfigStep $fake $h -NoMetricsPush
        if ($r.Args) { throw "cortex was run over an existing config: '$($r.Args)'" }
        if ([IO.File]::ReadAllText($config) -ne "metrics_push:`n  enabled: true`n") { throw 'the existing config was changed' }
        if ($r.Printed -notmatch 'applies only to a new config') { throw "it did not say -NoMetricsPush was not applied: $($r.Printed)" }
    }

    Check 'a cortex that cannot write a config only warns, and says how to turn the push off' {
        . Import-InstallFunction 'Write-Step', 'Initialize-CortexConfig'
        $fake = New-FakeCortex (Join-Path $root 'fake-fail') -Code 2
        $r = Invoke-ConfigStep $fake (Join-Path $root 'home-fail') -NoMetricsPush
        if ($null -ne $r.Config) { throw 'a config was written' }
        if ($r.Printed -notmatch 'Could not write') { throw "it did not say the write failed: $($r.Printed)" }
        if ($r.Printed -notmatch 'metrics_push.enabled: false') { throw "it did not say how to turn the push off: $($r.Printed)" }
    }

    if (-not $Offline) {
        Check 'finds the latest release from the github.com redirect, not the API' {
            . Import-InstallFunction 'Get-LatestTag'
            $tag = Get-LatestTag 'rossoctl/cortex' -RedirectOnly # no API fallback: the redirect itself must work
            if ($tag -notmatch '^v[0-9]') { throw "Get-LatestTag returned '$tag'" }
        }
    }

    # The user Path is written only on CI, into a throwaway registry key, never into the real
    # HKCU\Environment of whoever runs this.
    if ($env:CI -eq 'true') {
        Check 'adds to the Path in the registry keeping %VAR% entries, once' {
            . Import-InstallFunction 'Write-Step', 'Test-PathHasDir', 'Add-ToUserPath'
            $keyPath = 'Software\cortex-install-test-' + [Guid]::NewGuid().ToString('N')
            $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($keyPath)
            $orig = '%USERPROFILE%\AppData\Local\Microsoft\WindowsApps;C:\other'
            $key.SetValue('Path', $orig, [Microsoft.Win32.RegistryValueKind]::ExpandString)
            $key.Dispose()
            try {
                Add-ToUserPath 'C:\cortex-test-bin' -KeyPath $keyPath -NoBroadcast | Out-Null
                Add-ToUserPath 'C:\cortex-test-bin' -KeyPath $keyPath -NoBroadcast | Out-Null
                $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey($keyPath)
                $raw = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
                $kind = $key.GetValueKind('Path')
                $key.Dispose()
                if ($raw -ne "$orig;C:\cortex-test-bin") { throw "the Path became '$raw'" }
                if ($kind -ne [Microsoft.Win32.RegistryValueKind]::ExpandString) { throw "the Path's kind became $kind" }
            } finally {
                [Microsoft.Win32.Registry]::CurrentUser.DeleteSubKeyTree($keyPath, $false)
            }
        }
    }

    if ($Offline) {
        Write-Host 'skipped the checks that download a release (-Offline)'
    } elseif ($mirrorOK) {
        $mirror = Join-Path $root 'mirror'
        New-Item -ItemType Directory -Path $mirror | Out-Null
        $base = "https://github.com/rossoctl/cortex/releases/download/$Version"
        foreach ($f in 'checksums.txt', "agentop_${Version}_windows_${arch}.zip", "cortex_${Version}_windows_${arch}.zip") {
            Invoke-WebRequest -UseBasicParsing -Uri "$base/$f" -OutFile (Join-Path $mirror $f)
        }
        $url = 'file:///' + $mirror.Replace('\', '/')

        Check 'installs from a mirror, twice, with no downloaded mark left' {
            $dir = Join-Path $root 'twice'
            Assert-PathUnchanged {
                & $script -Version $Version -InstallDir $dir -NoPath -BaseUrl $url | Out-Null
                & $script -Version $Version -InstallDir $dir -NoPath -BaseUrl $url | Out-Null
            }
            Assert-Installed $dir
        }

        Check 'resolves a relative install folder' {
            Push-Location $root
            try {
                Assert-PathUnchanged { & $script -Version $Version -InstallDir 'relative-bin' -NoPath -BaseUrl $url | Out-Null }
            } finally { Pop-Location }
            Assert-Installed (Join-Path $root 'relative-bin')
        }

        Check 'refuses a binary held open without sharing, and changes nothing' {
            $dir = Join-Path $root 'twice'
            $agentop = Join-Path $dir 'agentop.exe'
            $before = (Get-Item -LiteralPath $agentop).LastWriteTimeUtc
            # Held as a scanner might hold it: no write, and no rename either (no FILE_SHARE_DELETE).
            $lock = [IO.File]::Open((Join-Path $dir 'cortex.exe'), 'Open', 'Read', 'Read')
            $refused = $false
            try {
                & $script -Version $Version -InstallDir $dir -NoPath -BaseUrl $url | Out-Null
            } catch {
                if ($_.Exception.Message -notmatch 'does not let it be renamed') { throw "stopped for another reason: $($_.Exception.Message)" }
                $refused = $true
            } finally { $lock.Dispose() }
            if (-not $refused) { throw 'it replaced a file that is in use' }
            if ((Get-Item -LiteralPath $agentop).LastWriteTimeUtc -ne $before) { throw 'agentop.exe was replaced before the refusal' }
        }

        Check 'stops on a checksum mismatch, and installs nothing' {
            $bad = Join-Path $root 'mirror-bad'
            Copy-Item -Recurse $mirror $bad
            [IO.File]::AppendAllText((Join-Path $bad "cortex_${Version}_windows_${arch}.zip"), 'x')
            $dir = Join-Path $root 'tamper'
            $stopped = $false
            try {
                & $script -Version $Version -InstallDir $dir -NoPath -BaseUrl ('file:///' + $bad.Replace('\', '/')) | Out-Null
            } catch {
                if ($_.Exception.Message -notmatch 'SHA-256 mismatch') { throw "stopped for another reason: $($_.Exception.Message)" }
                $stopped = $true
            }
            if (-not $stopped) { throw 'a tampered zip was installed' }
            if (Test-Path -LiteralPath $dir) { throw "the install folder was created: $dir" }
        }
    } else {
        Check 'installs from GitHub, as the one-liner does (options from the environment)' {
            $dir = Join-Path $root 'iex'
            # The one-liner runs at a user's prompt: the session's top-level scope. A fresh
            # PowerShell process gives the same scope here (this check's own scope is a compiled
            # scriptblock, which is not what a user has). Afterwards nothing of the install may
            # be left in that session: preferences, functions or parameters.
            $probe = @'
$ErrorActionPreference = 'Continue'
$ProgressPreference = 'Continue'
Get-Content -Raw $env:CORTEX_TEST_SCRIPT | Invoke-Expression | Out-Null
$leaks = @()
if ($ErrorActionPreference -ne 'Continue' -or $ProgressPreference -ne 'Continue') { $leaks += 'preferences' }
if (Get-Command Install-Cortex -ErrorAction SilentlyContinue) { $leaks += 'functions' }
foreach ($n in 'Version', 'InstallDir', 'NoPath', 'NoMetricsPush', 'Repo', 'BaseUrl') { if (Get-Variable -Name $n -ErrorAction SilentlyContinue) { $leaks += "`$$n" } }
if ($leaks) { "LEAKED: $($leaks -join ', ')" } else { 'CLEAN' }
'@
            $env:CORTEX_VERSION = $Version
            $env:CORTEX_INSTALL_DIR = $dir
            $env:CORTEX_NO_PATH = '1'
            $env:CORTEX_TEST_SCRIPT = $script
            try {
                $exe = (Get-Process -Id $PID).Path
                Assert-PathUnchanged { $script:probeOut = & $exe -NoProfile -ExecutionPolicy Bypass -Command $probe 2>&1 | Out-String }
            } finally {
                Remove-Item Env:CORTEX_VERSION, Env:CORTEX_INSTALL_DIR, Env:CORTEX_NO_PATH, Env:CORTEX_TEST_SCRIPT -ErrorAction SilentlyContinue
            }
            if ($script:probeOut -notmatch 'CLEAN') { throw "the piped install left something in the session: $($script:probeOut.Trim())" }
            Assert-Installed $dir
        }
    }
} finally {
    $env:USERPROFILE = $realProfile
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
}

if ($failures) { Write-Host "$failures check(s) failed"; exit 1 }
Write-Host 'all install.ps1 checks passed'
