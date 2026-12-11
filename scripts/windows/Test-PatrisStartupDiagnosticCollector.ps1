param([Parameter(Mandatory)][string]$Executable)

$ErrorActionPreference = 'Stop'
$executablePath = (Resolve-Path -LiteralPath $Executable).ProviderPath
$runner = Join-Path $PSScriptRoot 'Run-PatrisExportScheduledTask.ps1'
$ownerTemp = (Resolve-Path -LiteralPath ([IO.Path]::GetTempPath())).ProviderPath
$id = [Guid]::NewGuid().ToString('N')
$scratch = Join-Path $ownerTemp "patris-startup-collector-fixture-$id"
[void][IO.Directory]::CreateDirectory($scratch)
$config = Join-Path $scratch 'config.json'
$input = Join-Path $scratch 'fixture.json'
[IO.File]::WriteAllText($config,'{}')
[IO.File]::WriteAllText($input,'[]')
$private = 'fixture-toxic-argv-never-persist'
$cases = @(
    @{Name='flags'; Args=@('--startup-diagnostic',("--http=$private")); Trace='flags'; TraceCount=1},
    @{Name='options'; Args=@('--startup-diagnostic','--http=false','--ipc=false','--watch=false'); Trace='transport_options'; TraceCount=5},
    @{Name='default_off'; Args=@('--http=false','--ipc=false','--watch=false'); Trace=''; TraceCount=0}
)
try {
    foreach ($case in $cases) {
        $state = Join-Path $scratch ($case.Name + '.json')
        $flags = @('--config',$config) + $case.Args
        $encoded = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes((ConvertTo-Json -Compress -InputObject $flags)))
        $start = [Diagnostics.ProcessStartInfo]::new()
        $start.FileName = "$env:SystemRoot\System32\WindowsPowerShell\v1.0\powershell.exe"
        $start.WorkingDirectory = $scratch
        $start.UseShellExecute = $false
        $start.CreateNoWindow = $true
        $start.RedirectStandardOutput = $true
        $start.RedirectStandardError = $true
        $start.Arguments = "-NoProfile -NonInteractive -File `"$runner`" -Executable `"$executablePath`" -DbPath `"$input`" -Address 127.0.0.1:0 -ProcessStatePath `"$state`" -ExtraArgsBase64 $encoded"
        $start.EnvironmentVariables.Clear()
        foreach ($name in @('SystemRoot','windir','ComSpec','PATHEXT','SystemDrive','USERNAME','USERDOMAIN')) {
            $value = [Environment]::GetEnvironmentVariable($name)
            if ($value) { $start.EnvironmentVariables[$name] = $value }
        }
        $start.EnvironmentVariables['PATH'] = "$([IO.Path]::GetDirectoryName($executablePath));$env:SystemRoot\System32;$env:SystemRoot"
        foreach ($name in @('APPDATA','LOCALAPPDATA','USERPROFILE','TEMP','TMP')) { $start.EnvironmentVariables[$name] = $scratch }
        $child = [Diagnostics.Process]::Start($start)
        try {
            $stdout = $child.StandardOutput.ReadToEndAsync()
            $stderr = $child.StandardError.ReadToEndAsync()
            if (!$child.WaitForExit(15000)) { throw ('Owned launcher timed out: ' + $case.Name) }
            if ($child.ExitCode -ne 1) { throw ('Expected intentional startup exit 1: ' + $case.Name) }
            # Never include either stream in an assertion or fixture receipt.
            $null = $stdout.GetAwaiter().GetResult()
            $null = $stderr.GetAwaiter().GetResult()
        } finally {
            if (!$child.HasExited) { $child.Kill(); $null = $child.WaitForExit(6000) }
            $child.Dispose()
        }
        $receipts = @(Get-ChildItem -LiteralPath $scratch -Filter ($case.Name + '.json.startup-*.jsonl'))
        if ($case.TraceCount -eq 0) {
            if ($receipts.Count -ne 0) { throw 'Default launcher unexpectedly enabled diagnostics.' }
            continue
        }
        if ($receipts.Count -ne 1) { throw ('Missing single owned receipt: ' + $case.Name) }
        $lines = @(Get-Content -LiteralPath $receipts[0].FullName)
        if ($lines.Count -ne $case.TraceCount -or ($lines -join "\n").Contains($private)) {
            throw ('Unbounded or contaminated receipt: ' + $case.Name)
        }
        $entries = @($lines | ForEach-Object { ConvertFrom-Json -InputObject $_ })
        if ($entries[-1].kind -cne 'patris-startup' -or $entries[-1].stage -cne $case.Trace -or $entries[-1].state -cne 'failed') {
            throw ('Wrong terminal stage: ' + $case.Name)
        }
    }
    Write-Output 'PASS Windows launcher kept only typed Go startup diagnostics; default remained off.'
} finally {
    $resolved = (Resolve-Path -LiteralPath $scratch).ProviderPath
    if ([IO.Path]::GetDirectoryName($resolved).TrimEnd('\') -ine $ownerTemp.TrimEnd('\') -or
        [IO.Path]::GetFileName($resolved) -cne "patris-startup-collector-fixture-$id") {
        throw 'Unexpected scratch path; cleanup refused.'
    }
    Remove-Item -LiteralPath $resolved -Recurse
}
