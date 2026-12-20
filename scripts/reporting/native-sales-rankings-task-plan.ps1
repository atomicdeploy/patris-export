[CmdletBinding()]
param(
    [Parameter(Mandatory=$true)][string]$ExpectedSid,
    [Parameter(Mandatory=$true)][string]$NodeExe,
    [Parameter(Mandatory=$true)][string]$HeadlessExe,
    [Parameter(Mandatory=$true)][string]$HeadlessSha256,
    [Parameter(Mandatory=$true)][string]$Reader,
    [Parameter(Mandatory=$true)][string]$ReaderSha256,
    [Parameter(Mandatory=$true)][string]$Config,
    [Parameter(Mandatory=$true)][DateTimeOffset]$StartAt,
    [string]$ExpectedDisabledTaskSha256
)
$ErrorActionPreference = 'Stop'
# Emits a reviewable, disabled proposal only. No registration, enabling, start,
# filesystem write, Office transfer, or change to any existing task.
$taskName = 'Digitalogic-Patris-HomeSalesRankings'
function Assert-Hash([string]$File, [string]$Sha) {
    if ($Sha -cnotmatch '^[0-9a-f]{64}$' -or
        (Get-FileHash -LiteralPath $File -Algorithm SHA256).Hash.ToLowerInvariant() -cne $Sha) { throw 'source_pin' }
}
function Quote-Arg([string]$Value) {
    if ([string]::IsNullOrWhiteSpace($Value) -or $Value -match '["\r\n]' -or $Value.EndsWith('\')) { throw 'argument_shape' }
    return '"' + $Value + '"'
}
function Xml-Escape([string]$Value) { return [Security.SecurityElement]::Escape($Value) }

$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
if ($identity.IsSystem -or $identity.IsAnonymous -or $identity.User.Value -cne $ExpectedSid) { throw 'execution_context' }
$lockDirectory = Join-Path $env:LOCALAPPDATA 'AtomicDeploy\PatrisExport\home-rankings'
$existing = @(Get-ScheduledTask -ErrorAction Stop | Where-Object { $_.TaskPath -eq '\' -and $_.TaskName -eq $taskName })
if ($ExpectedDisabledTaskSha256) {
    if ($ExpectedDisabledTaskSha256 -cnotmatch '^[0-9a-f]{64}$' -or $existing.Count -ne 1 -or
        [string]$existing[0].State -cne 'Disabled' -or $existing[0].Settings.Enabled -or
        [int]$existing[0].Principal.LogonType -ne 3 -or [int]$existing[0].Principal.RunLevel -ne 0 -or
        (Test-Path -LiteralPath (Join-Path $lockDirectory 'dispatch.lock'))) { throw 'replacement_preimage' }
    $priorUser = [string]$existing[0].Principal.UserId
    if ($priorUser -notlike 'S-1-*') { $priorUser = ([Security.Principal.NTAccount]::new($priorUser)).Translate([Security.Principal.SecurityIdentifier]).Value }
    $priorXml = Export-ScheduledTask -TaskName $taskName -TaskPath '\'
    $hasher = [Security.Cryptography.SHA256]::Create()
    try { $priorSha = -join ($hasher.ComputeHash([Text.Encoding]::UTF8.GetBytes($priorXml)) | ForEach-Object { $_.ToString('x2') }) } finally { $hasher.Dispose() }
    if ($priorUser -cne $ExpectedSid -or $priorSha -cne $ExpectedDisabledTaskSha256) { throw 'replacement_preimage' }
} elseif ($existing.Count) { throw 'task_already_exists' }
if ($StartAt -le [DateTimeOffset]::UtcNow) { throw 'start_boundary_must_be_future' }
Assert-Hash $HeadlessExe $HeadlessSha256
Assert-Hash $Reader $ReaderSha256
foreach ($p in @($NodeExe,$Config,'C:\Patris\data4\wraz.db','C:\Patris\lang2.txt')) {
    if (!(Test-Path -LiteralPath $p -PathType Leaf)) { throw 'required_file_missing' }
}
$root = $PSScriptRoot
$runner = Join-Path $root 'run-native-sales-rankings-dispatcher.ps1'
$dispatcher = Join-Path $root 'native-sales-rankings-dispatcher.cjs'
$ranker = Join-Path $root 'native-sales-rankings.cjs'
$dispatcherSha = (Get-FileHash -LiteralPath $dispatcher -Algorithm SHA256).Hash.ToLowerInvariant()
$rankerSha = (Get-FileHash -LiteralPath $ranker -Algorithm SHA256).Hash.ToLowerInvariant()
$configSha = (Get-FileHash -LiteralPath $Config -Algorithm SHA256).Hash.ToLowerInvariant()
$runnerSha = (Get-FileHash -LiteralPath $runner -Algorithm SHA256).Hash.ToLowerInvariant()
$arguments = @('-NoLogo','-NoProfile','-NonInteractive','-WindowStyle','Hidden','-File',(Quote-Arg $runner),
    '-NodeExe',(Quote-Arg $NodeExe),'-Dispatcher',(Quote-Arg $dispatcher),'-DispatcherSha256',$dispatcherSha,
    '-RankerSha256',$rankerSha,'-Reader',(Quote-Arg $Reader),'-ReaderSha256',$ReaderSha256,
    '-Config',(Quote-Arg $Config),'-ConfigSha256',$configSha,'-ExpectedSid',$ExpectedSid) -join ' '
$start = $StartAt.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ',[Globalization.CultureInfo]::InvariantCulture)
$uri = "\$taskName"
$execXml = Xml-Escape $HeadlessExe
$argsXml = Xml-Escape $arguments
$rootXml = Xml-Escape $root
$sidXml = Xml-Escape $ExpectedSid
$xml = @"
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><URI>$uri</URI><Description>Patris native rank-only sales feed, single fresh snapshot per cadence.</Description></RegistrationInfo>
  <Triggers><TimeTrigger><Repetition><Interval>PT1M</Interval><StopAtDurationEnd>false</StopAtDurationEnd></Repetition><StartBoundary>$start</StartBoundary><Enabled>true</Enabled></TimeTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>$sidXml</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy><DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries><AllowHardTerminate>true</AllowHardTerminate><StartWhenAvailable>true</StartWhenAvailable><RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable><AllowStartOnDemand>true</AllowStartOnDemand><Enabled>false</Enabled><Hidden>false</Hidden><ExecutionTimeLimit>PT2M30S</ExecutionTimeLimit><Priority>7</Priority></Settings>
  <Actions Context="Author"><Exec><Command>$execXml</Command><Arguments>$argsXml</Arguments><WorkingDirectory>$rootXml</WorkingDirectory></Exec></Actions>
</Task>
"@
# Local Windows validates the XML shape without registering it. Report any
# missing lock directory as a future owner precondition; do not create it.
[xml]$validated = $xml
[ordered]@{
    schema = 'patris.sales-rankings-task-proposal.v1'
    task_name = $taskName
    installed = $false
    enabled = $false
    requires_owner_release = $true
    replacement_of = $(if ($ExpectedDisabledTaskSha256) { $ExpectedDisabledTaskSha256 } else { $null })
    lock_directory = $lockDirectory
    lock_directory_present = [bool](Test-Path -LiteralPath $lockDirectory -PathType Container)
    pins = [ordered]@{ headless_sha256=$HeadlessSha256; reader_sha256=$ReaderSha256; runner_sha256=$runnerSha; dispatcher_sha256=$dispatcherSha; ranker_sha256=$rankerSha; config_sha256=$configSha }
    xml = $validated.OuterXml
} | ConvertTo-Json -Depth 4 -Compress
