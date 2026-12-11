param([string]$InspectLocalProfile)

$ErrorActionPreference = "Stop"
$launcher = Join-Path $PSScriptRoot "Run-PatrisExportScheduledTask.ps1"
$powershell = Join-Path $env:SystemRoot "System32\WindowsPowerShell\v1.0\powershell.exe"
$work = Join-Path ([IO.Path]::GetTempPath()) ("patris-office-ssh-" + [Guid]::NewGuid().ToString("N"))
[void][IO.Directory]::CreateDirectory($work)

$tokens = $null
$parseErrors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($launcher, [ref]$tokens, [ref]$parseErrors)
if ($parseErrors.Count -ne 0) { throw "The maintained launcher did not parse." }
foreach ($name in @("ConvertTo-ProcessArgument", "Initialize-PatrisOfficeSshJob", "New-PatrisOfficeSshEnvironment", "Get-PatrisOfficeReversePlan")) {
    $definition = $ast.Find({
        param($node)
        $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name
    }, $true)
    if (!$definition) { throw "Missing maintained test seam: $name" }
    . ([ScriptBlock]::Create($definition.Extent.Text))
}
Initialize-PatrisOfficeSshJob

function Wait-FixtureFile {
    param([string]$Path)
    $clock = [Diagnostics.Stopwatch]::StartNew()
    do {
        if (Test-Path -LiteralPath $Path -PathType Leaf) { return }
        Start-Sleep -Milliseconds 100
    } while ($clock.ElapsedMilliseconds -lt 10000)
    throw "The local custody fixture did not produce its receipt."
}

$envName = "PATRIS_FIXTURE_OFFICE_TOKEN"
$old = [Environment]::GetEnvironmentVariable($envName, "Process")
$fixturePath = Join-Path $work "Child.ps1"
@'
param([string]$Receipt)
$result = [ordered]@{
    containsSentinel = [bool][Environment]::GetEnvironmentVariable("PATRIS_FIXTURE_OFFICE_TOKEN")
    pid = $PID
}
[IO.File]::WriteAllText($Receipt, (ConvertTo-Json -InputObject $result -Compress))
Start-Sleep -Seconds 30
'@ | Set-Content -LiteralPath $fixturePath -Encoding utf8
$normalReceipt = Join-Path $work "normal.json"
$crashReceipt = Join-Path $work "crash.json"
$worker = $null
$crashChild = $null

try {
    [Environment]::SetEnvironmentVariable($envName, "isolated-token-sentinel-not-a-secret", "Process")
    $parameters = @($powershell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", $fixturePath, $normalReceipt)
    $command = ($parameters | ForEach-Object { ConvertTo-ProcessArgument $_ }) -join " "
    $normal = [Patris.Windows.OfficeSshProcess]::new($powershell, $command, $work, (New-PatrisOfficeSshEnvironment))
    try {
        Wait-FixtureFile -Path $normalReceipt
        $captured = Get-Content -LiteralPath $normalReceipt -Raw | ConvertFrom-Json
        if ($captured.containsSentinel -ne $false -or [int]$captured.pid -ne $normal.Id -or $normal.WaitForExit(0)) {
            throw "Fixture observed unexpected process identity or secret inheritance."
        }
        $exactNormal = Get-Process -Id $normal.Id
        if ($exactNormal.StartTime.ToUniversalTime().Ticks -ne ([DateTimeOffset]::Parse($normal.StartUtc)).UtcTicks) {
            throw "The process-handle clock did not identify the live SSH fixture."
        }
    } finally { $normal.Dispose() }
    if (-not $exactNormal.HasExited) { throw "Normal managed Stop did not close the child process." }

    $workerPath = Join-Path $work "OrphanProbe.ps1"
@'
param([string]$Launcher,[string]$Child,[string]$Receipt,[string]$Work)
$ErrorActionPreference = "Stop"
$powershell = Join-Path $env:SystemRoot "System32\WindowsPowerShell\v1.0\powershell.exe"
$tokens = $null
$errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($Launcher,[ref]$tokens,[ref]$errors)
foreach ($name in @("ConvertTo-ProcessArgument", "Initialize-PatrisOfficeSshJob", "New-PatrisOfficeSshEnvironment")) {
    $definition=$ast.Find({param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name},$true)
    . ([ScriptBlock]::Create($definition.Extent.Text))
}
Initialize-PatrisOfficeSshJob
$argv=@($powershell,"-NoProfile","-NonInteractive","-ExecutionPolicy","Bypass","-File",$Child,"$Receipt.child")
$cmd=($argv|ForEach-Object{ConvertTo-ProcessArgument $_})-join " "
$childProcess=[Patris.Windows.OfficeSshProcess]::new($powershell,$cmd,$Work,(New-PatrisOfficeSshEnvironment))
[IO.File]::WriteAllText($Receipt,(ConvertTo-Json -InputObject @{pid=$childProcess.Id;start=$childProcess.StartUtc} -Compress))
Start-Sleep -Seconds 30
'@ | Set-Content -LiteralPath $workerPath -Encoding utf8
    $argv = @("-NoProfile","-NonInteractive","-ExecutionPolicy","Bypass","-File",$workerPath,$launcher,$fixturePath,$crashReceipt,$work)
    $command = ($argv | ForEach-Object { ConvertTo-ProcessArgument $_ }) -join " "
    $worker = Start-Process -FilePath $powershell -ArgumentList $command -WindowStyle Hidden -PassThru
    Wait-FixtureFile -Path $crashReceipt
    $identity = Get-Content -LiteralPath $crashReceipt -Raw | ConvertFrom-Json
    $crashChild = Get-Process -Id ([int]$identity.pid)
    if ($crashChild.StartTime.ToUniversalTime().Ticks -ne ([DateTimeOffset]::Parse($identity.start)).UtcTicks -or
        $crashChild.Path -ine $powershell) {
        $crashChild = $null
        throw "The restart fixture child identity does not match the owned receipt."
    }
    $worker.Kill()
    if (!$worker.WaitForExit(7000) -or !$crashChild.WaitForExit(7000)) {
        throw "Abrupt launcher termination left a child behind."
    }

    & {
        $deployRoot = Join-Path $work "guard-fixture"
        [void][IO.Directory]::CreateDirectory($deployRoot)
        $processStatePath = Join-Path $deployRoot "not-a-live-process.json"
        $profilePath = Join-Path $deployRoot "patris-reverse-ssh.json"
        $installer = Join-Path $PSScriptRoot "Install-PatrisExportScheduledTask.ps1"
        $installerAst = [System.Management.Automation.Language.Parser]::ParseFile($installer,[ref]$tokens,[ref]$parseErrors)
        $guard = $installerAst.Find({param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and
            $node.Name -eq "Assert-PatrisOfficeSshChildGone"}, $true)
        . ([ScriptBlock]::Create($guard.Extent.Text))
        function Get-CimInstance {
            # Feed exact command shapes to the real installer guard; do not
            # start a competing SSH process or look up a production listener.
            [pscustomobject]@{CommandLine = $fixtureCommand}
        }
        $config = @{enabled=$true;remote_port=41235;local_port=41236}
        $config | ConvertTo-Json | Set-Content -LiteralPath $profilePath -Encoding utf8
        $fixtureCommand = "ssh -R 127.0.0.1:41234:127.0.0.1:41236 example.invalid"
        Assert-PatrisOfficeSshChildGone
        $fixtureCommand = "ssh -R 127.0.0.1:41235:127.0.0.1:41236 example.invalid"
        $held = $false
        try { Assert-PatrisOfficeSshChildGone }
        catch { $held = $_.Exception.Message -like "*child exit was not confirmed*" }
        if (!$held) { throw "An existing unowned forward did not block restart." }
    }

    if ($InspectLocalProfile) {
        $dummy = Join-Path $work "inspect-only.exe"
        [IO.File]::WriteAllBytes($dummy, [byte[]]@(0))
        $ssh = Join-Path $env:SystemRoot "System32\OpenSSH\ssh.exe"
        $configPath = Join-Path $work "patris-reverse-ssh.json"
        $sample = Get-Content -LiteralPath $InspectLocalProfile -Raw | ConvertFrom-Json
        if ($sample.enabled -isnot [bool] -or $sample.enabled) { throw "Inspection requires a disabled local profile." }
        Copy-Item -LiteralPath $InspectLocalProfile -Destination $configPath
        $expectedPeer = [regex]::Escape("$($sample.user)@$($sample.host)")
        $expectedForward = [regex]::Escape("127.0.0.1:$($sample.remote_port):127.0.0.1:$($sample.local_port)")
        $preflight = & $powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $launcher -Executable $dummy -DbPath (Join-Path $work "not-read.db") -InspectReverseSshTunnel
        if ($LASTEXITCODE -ne 0 -or ($preflight -join " ") -notmatch $expectedPeer -or ($preflight -join " ") -notmatch $expectedForward) {
            throw "The exact disabled local profile failed inspection."
        }
        $InspectReverseSshTunnel = $true
        $plan = Get-PatrisOfficeReversePlan -WorkingDirectory $work
        $arguments = @("-G") + $plan.Arguments
        $resolved = @(& $ssh @arguments 2>$null)
        if ($LASTEXITCODE -ne 0 -or @($resolved | Where-Object { $_ -match '^remoteforward ' }).Count -ne 1 -or
            @($resolved | Where-Object { $_ -match '^(localforward|dynamicforward) ' }).Count -ne 0 -or
            "hostname $($sample.host)" -notin $resolved -or "port $($sample.ssh_port)" -notin $resolved -or
            "user $($sample.user)" -notin $resolved) {
            throw "OpenSSH effective config did not preserve the one scoped reverse route."
        }
        $sample.ssh_executable_sha256 = "0" * 64
        $sample | ConvertTo-Json | Set-Content -LiteralPath $configPath -Encoding utf8
        $bad = Start-Process -FilePath $powershell -ArgumentList (
            @("-NoProfile","-NonInteractive","-ExecutionPolicy","Bypass","-File",$launcher,"-Executable",$dummy,"-DbPath",(Join-Path $work "not-read.db"),"-InspectReverseSshTunnel") |
            ForEach-Object { ConvertTo-ProcessArgument $_ }
        ) -WindowStyle Hidden -PassThru -Wait
        if ($bad.ExitCode -eq 0) { throw "An executable hash mismatch passed inspection." }
        Write-Output "PASS: exact disabled local SSH profile; changed executable pin rejected."
    }
    Write-Output "PASS: owned job launch, clean child environment, normal Stop, abrupt supervisor exit, unowned-forward restart hold."
} finally {
    if ($worker -and !$worker.HasExited) { $worker.Kill(); [void]$worker.WaitForExit(5000) }
    if ($crashChild -and !$crashChild.HasExited) { $crashChild.Kill(); [void]$crashChild.WaitForExit(5000) }
    [Environment]::SetEnvironmentVariable($envName, $old, "Process")
}
