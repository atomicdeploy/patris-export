[CmdletBinding()]
param(
    [Parameter(Mandatory=$true)][string]$NodeExe,
    [Parameter(Mandatory=$true)][string]$HeadlessExe,
    [Parameter(Mandatory=$true)][string]$HeadlessSha256,
    [Parameter(Mandatory=$true)][string]$Reader,
    [Parameter(Mandatory=$true)][string]$ReaderSha256,
    [Parameter(Mandatory=$true)][string]$Config,
    [string]$ExpectedDisabledTaskSha256
)
$ErrorActionPreference = 'Stop'
# Native source test: only an unregistered COM task object and an isolated
# fake dispatcher. Never invokes the actual dispatcher, SSH or Task Scheduler
# registration.
function Assert([bool]$Condition,[string]$Reason) { if (!$Condition) { throw $Reason } }
$taskName = 'Digitalogic-Patris-HomeSalesRankings'
$sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
function Assert-TaskPreimage {
    $hit = Get-ScheduledTask -ErrorAction Stop | Where-Object { $_.TaskPath -eq '\' -and $_.TaskName -eq $taskName }
    if (!$ExpectedDisabledTaskSha256) { Assert (!$hit) 'unexpected registered ranking task'; return }
    Assert ($hit -and [string]$hit.State -ceq 'Disabled' -and !$hit.Settings.Enabled) 'disabled task preimage'
    $digest = [Security.Cryptography.SHA256]::Create()
    try { $actual = -join ($digest.ComputeHash([Text.Encoding]::UTF8.GetBytes((Export-ScheduledTask -TaskName $taskName -TaskPath '\'))) | ForEach-Object { $_.ToString('x2') }) } finally { $digest.Dispose() }
    Assert ($actual -ceq $ExpectedDisabledTaskSha256) 'disabled task SHA unchanged'
}
Assert-TaskPreimage
$planArgs = @{ExpectedSid=$sid;NodeExe=$NodeExe;HeadlessExe=$HeadlessExe;HeadlessSha256=$HeadlessSha256;Reader=$Reader;ReaderSha256=$ReaderSha256;Config=$Config;StartAt=[DateTimeOffset]::UtcNow.AddMinutes(10)}
if ($ExpectedDisabledTaskSha256) { $planArgs.ExpectedDisabledTaskSha256=$ExpectedDisabledTaskSha256 }
$plan = & (Join-Path $PSScriptRoot 'native-sales-rankings-task-plan.ps1') @planArgs | ConvertFrom-Json
Assert ($plan.task_name -ceq $taskName -and !$plan.installed -and !$plan.enabled -and $plan.requires_owner_release) 'plan state'
if ($ExpectedDisabledTaskSha256) {
    Assert ($plan.replacement_of -ceq $ExpectedDisabledTaskSha256) 'replacement plan pin'
    $wrongArgs = $planArgs.Clone(); $wrongArgs.ExpectedDisabledTaskSha256 = '0'*64
    $refused = $false
    try { & (Join-Path $PSScriptRoot 'native-sales-rankings-task-plan.ps1') @wrongArgs | Out-Null } catch { $refused = $_.Exception.Message -eq 'replacement_preimage' }
    Assert $refused 'wrong disabled task preimage not refused'
}
$service = New-Object -ComObject 'Schedule.Service'
$service.Connect()
$definition = $service.NewTask(0)
$definition.XmlText = $plan.xml
Assert (!$definition.Settings.Enabled -and $definition.Settings.MultipleInstances -eq 2) 'native task settings'
$nativePrincipal = [string]$definition.Principal.UserId
if ($nativePrincipal -notlike 'S-1-*') {
    $nativePrincipal = ([Security.Principal.NTAccount]::new($nativePrincipal)).Translate([Security.Principal.SecurityIdentifier]).Value
}
Assert ($definition.Principal.LogonType -eq 3 -and $definition.Principal.RunLevel -eq 0 -and $nativePrincipal -ceq $sid) 'native owner context'
Assert ($definition.Triggers.Count -eq 1 -and $definition.Triggers.Item(1).Repetition.Interval -ceq 'PT1M') 'native minute cadence'
Assert ($definition.Actions.Count -eq 1 -and [IO.Path]::GetFullPath($definition.Actions.Item(1).Path) -ieq [IO.Path]::GetFullPath($HeadlessExe)) 'native fixed headless executor'
Assert ($definition.Settings.ExecutionTimeLimit -ceq 'PT2M30S') 'native bounded task deadline'
# Exercise the real PowerShell runner and existing headless executable with
# a fake Node child that cannot reach SSH. The fixture writes only its marker
# inside a newly created test-owned scratch directory.
$tempRoot = [IO.Path]::GetFullPath([IO.Path]::GetTempPath())
$dir = [IO.Path]::GetFullPath((Join-Path $tempRoot ('patris-rank-plan-test-' + [Guid]::NewGuid().ToString('N'))))
Assert ($dir.StartsWith($tempRoot,[StringComparison]::OrdinalIgnoreCase)) 'scratch boundary'
[IO.Directory]::CreateDirectory($dir) | Out-Null
$fake = Join-Path $dir 'fake-dispatcher.cjs'
$ranker = Join-Path $dir 'native-sales-rankings.cjs'
$marker = Join-Path $dir 'marker.json'
$runner = Join-Path $PSScriptRoot 'run-native-sales-rankings-dispatcher.ps1'
try {
    [IO.File]::WriteAllText($fake,@'
'use strict';const fs=require('node:fs'),path=require('node:path');
const a=process.argv.slice(2);
if(a[0]!=='--execute'||a.length!==11||a[7]!=='--source'||a[8]!=='C:\\Patris\\data4\\wraz.db'||a[9]!=='--language'||a[10]!=='C:\\Patris\\lang2.txt')process.exit(41);
fs.writeFileSync(path.join(__dirname,'marker.json'), JSON.stringify({fake:true}));
process.exit(0);
'@,[Text.UTF8Encoding]::new($false))
    [IO.File]::WriteAllText($ranker,'// intentionally inert local test fixture',[Text.UTF8Encoding]::new($false))
    $fakeSha = (Get-FileHash -LiteralPath $fake -Algorithm SHA256).Hash.ToLowerInvariant()
    $rankerSha = (Get-FileHash -LiteralPath $ranker -Algorithm SHA256).Hash.ToLowerInvariant()
    $configSha = (Get-FileHash -LiteralPath $Config -Algorithm SHA256).Hash.ToLowerInvariant()
    $common = @('-NoLogo','-NoProfile','-NonInteractive','-WindowStyle','Hidden','-File',$runner,
        '-NodeExe',$NodeExe,'-Dispatcher',$fake,'-RankerSha256',$rankerSha,'-Reader',$Reader,
        '-ReaderSha256',$ReaderSha256,'-Config',$Config,'-ConfigSha256',$configSha,'-ExpectedSid',$sid)
    function Invoke-HeadlessFixture([string]$Pin) {
        $nativeArgs = @($common) + @('-DispatcherSha256',$Pin)
        $quoted = @($nativeArgs | ForEach-Object {
            if ($_ -match '["\r\n]' -or $_.EndsWith('\')) { throw 'fixture argument shape' }
            '"' + $_ + '"'
        }) -join ' '
        $p = Start-Process -FilePath $HeadlessExe -ArgumentList $quoted -PassThru -Wait -WindowStyle Hidden
        return $p.ExitCode
    }
    $wrongExit = Invoke-HeadlessFixture ('0'*64)
    Assert ($wrongExit -ne 0 -and !(Test-Path -LiteralPath $marker)) 'invalid pins started child'
    $goodExit = Invoke-HeadlessFixture $fakeSha
    $hasMarker = Test-Path -LiteralPath $marker
    Assert ($goodExit -eq 0 -and $hasMarker) "headless wrapper fake exit or marker (exit=$goodExit, marker=$hasMarker)"
    Assert ((Get-Content -LiteralPath $marker -Raw | ConvertFrom-Json).fake) 'fake child receipt'
} finally {
    foreach ($f in @($fake,$ranker,$marker)) {
        if (Test-Path -LiteralPath $f) { Remove-Item -LiteralPath $f -Force }
    }
    if (Test-Path -LiteralPath $dir) { Remove-Item -LiteralPath $dir }
}
Assert-TaskPreimage
[ordered]@{native_unregistered_plan=$true; disabled=$true; ignore_new=$true; interval='PT1M'; interactive_limited=$true; fake_wrapper_pass=$true; invalid_pins_refused=$true; task_registered=$false; network_attempted=$false; lock_directory_present=$plan.lock_directory_present} | ConvertTo-Json -Compress
