[CmdletBinding()]
param(
    [Parameter(Mandatory=$true)][string]$NodeExe,
    [Parameter(Mandatory=$true)][string]$Dispatcher,
    [Parameter(Mandatory=$true)][string]$DispatcherSha256,
    [Parameter(Mandatory=$true)][string]$RankerSha256,
    [Parameter(Mandatory=$true)][string]$Reader,
    [Parameter(Mandatory=$true)][string]$ReaderSha256,
    [Parameter(Mandatory=$true)][string]$Config,
    [Parameter(Mandatory=$true)][string]$ConfigSha256,
    [Parameter(Mandatory=$true)][string]$ExpectedSid
)
$ErrorActionPreference = 'Stop'
# Invoked only after a separately authorized production release. The wrapper
# uses the existing HeadlessPowerShell job owner and never registers a task.
try {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    if ($identity.IsSystem -or $identity.IsAnonymous -or $identity.User.Value -cne $ExpectedSid) { throw 'execution_context' }
    $ranker = Join-Path ([IO.Path]::GetDirectoryName($Dispatcher)) 'native-sales-rankings.cjs'
    foreach ($pair in @(@($Dispatcher,$DispatcherSha256),@($ranker,$RankerSha256),@($Config,$ConfigSha256))) {
        if ($pair[1] -cnotmatch '^[0-9a-f]{64}$' -or
            (Get-FileHash -LiteralPath $pair[0] -Algorithm SHA256).Hash.ToLowerInvariant() -cne $pair[1]) { throw 'source_pin' }
    }
    if (!(Test-Path -LiteralPath $NodeExe -PathType Leaf)) { throw 'execution_context' }
    $argv = @($Dispatcher,'--execute','--reader',$Reader,'--reader-sha256',$ReaderSha256,
        '--config',$Config,'--source','C:\Patris\data4\wraz.db','--language','C:\Patris\lang2.txt')
    & $NodeExe @argv
    exit $LASTEXITCODE
} catch {
    $reason = if ($_.Exception.Message -in @('execution_context','source_pin')) { $_.Exception.Message } else { 'runner_unavailable' }
    [Console]::Error.WriteLine(('{"error":"' + $reason + '"}'))
    exit 1
}
