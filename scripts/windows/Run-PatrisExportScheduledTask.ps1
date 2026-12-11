param(
    [Parameter(Mandatory = $true)]
    [string]$Executable,
    [Parameter(Mandatory = $true)]
    [string]$DbPath,
    [string]$Address = ":18080",
    [string]$Debounce = "500ms",
    [string]$EnvironmentVariableNames = "",
    [string]$ProtectedEnvironmentVariableNames = "",
    [string]$ExtraArgsBase64 = "",
    [string]$ProcessStatePath = "",
    [switch]$InspectReverseSshTunnel,
    [string]$InspectReverseSshProfilePath = ""
)

$ErrorActionPreference = "Stop"

# Optional local receipt for the exact Go startup-stage projection. Other
# child output is drained but never written anywhere by this collector.
function Initialize-PatrisStartupDiagnosticCollector {
    if ("Patris.Windows.StartupDiagnosticCollector" -as [type]) { return }
    Add-Type -TypeDefinition @'
using System;
using System.Diagnostics;
using System.IO;
using System.Text;
using System.Text.RegularExpressions;
using System.Threading;
namespace Patris.Windows {
    public sealed class StartupDiagnosticCollector : IDisposable {
        private readonly object gate = new object();
        private readonly FileStream receipt;
        private readonly ManualResetEvent completed = new ManualResetEvent(false);
        private bool disposed;
        private static readonly Regex Shape = new Regex(
            "^\\{\"kind\":\"patris-startup\",\"stage\":\"(flags|arguments|license|config_load|config_environment|transform_mapping|database_path|transport_options|event_delivery_options|config_persist|character_map|server_construct|watch_options|watch_start|ipc_serve|http_serve)\",\"state\":(\"begin\"|\"ok\"|\"failed\",\"class\":\"(invalid|permission|not_found|json_syntax|json_type|os_error|other)\"(,\"errno\":[0-9]{1,10})?)\\}$",
            RegexOptions.CultureInvariant);
        public StartupDiagnosticCollector(string path) {
            receipt = new FileStream(path, FileMode.CreateNew, FileAccess.Write, FileShare.Read);
        }
        public void Start(Process process) {
            StreamReader stderr = process.StandardError;
            StreamReader stdout = process.StandardOutput;
            ThreadPool.QueueUserWorkItem(delegate { Drain(stdout, false); });
            ThreadPool.QueueUserWorkItem(delegate {
                try { Drain(stderr, true); } finally { completed.Set(); }
            });
        }
        private void Drain(StreamReader stream, bool inspect) {
            char[] buffer = new char[2048];
            StringBuilder line = new StringBuilder(240);
            int budget = inspect ? 65536 : 0;
            int kept = 0;
            bool oversized = false;
            try {
                int count;
                while ((count = stream.Read(buffer, 0, buffer.Length)) > 0) {
                    for (int i = 0; i < count && budget > 0 && kept < 64; i++, budget--) {
                        char c = buffer[i];
                        if (c == '\n') {
                            if (!oversized && Retain(line.ToString().TrimEnd('\r'))) kept++;
                            line.Length = 0;
                            oversized = false;
                        } else if (line.Length < 240) {
                            line.Append(c);
                        } else {
                            oversized = true;
                        }
                    }
                }
            } catch (IOException) {
            } catch (ObjectDisposedException) { }
        }
        private bool Retain(string line) {
            if (!Shape.IsMatch(line)) return false;
            lock (gate) {
                if (disposed) return false;
                byte[] bytes = Encoding.ASCII.GetBytes(line + "\n");
                receipt.Write(bytes, 0, bytes.Length);
                receipt.Flush(true);
                return true;
            }
        }
        public bool WaitForReceiptDrain() { return completed.WaitOne(1200); }
        public void Dispose() {
            lock (gate) {
                if (disposed) return;
                disposed = true;
                receipt.Dispose();
            }
        }
    }
}
'@
}

function ConvertTo-ProcessArgument {
    param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Value)

    if ($Value.IndexOf([char]0) -ge 0 -or $Value -match "[`r`n]") {
        throw "Scheduled-task arguments cannot contain nulls or newlines."
    }
    if ($Value -notmatch '[\s"]') {
        return $Value
    }

    $result = New-Object System.Text.StringBuilder
    [void]$result.Append('"')
    $backslashes = 0
    foreach ($character in $Value.ToCharArray()) {
        if ($character -eq '\') {
            $backslashes++
            continue
        }
        if ($character -eq '"') {
            [void]$result.Append((('\' * (($backslashes * 2) + 1)) -join ""))
            [void]$result.Append('"')
            $backslashes = 0
            continue
        }
        if ($backslashes -gt 0) {
            [void]$result.Append((('\' * $backslashes) -join ""))
            $backslashes = 0
        }
        [void]$result.Append($character)
    }
    if ($backslashes -gt 0) {
        [void]$result.Append((('\' * ($backslashes * 2)) -join ""))
    }
    [void]$result.Append('"')
    return $result.ToString()
}

function Initialize-PatrisOfficeSshJob {
    if ('Patris.Windows.OfficeSshProcess' -as [type]) { return }
    Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Text;

namespace Patris.Windows {
    // Install the job atomically at process creation, not after launching SSH.
    // Task Scheduler may terminate the launcher without running PowerShell finally.
    public sealed class OfficeSshProcess : IDisposable {
        private IntPtr job, process;
        public readonly int Id;
        public readonly string StartUtc;

        [StructLayout(LayoutKind.Sequential)]
        private struct BasicLimit {
            public long ProcessTime, JobTime;
            public uint Flags;
            public UIntPtr MinWorkingSet, MaxWorkingSet;
            public uint ProcessLimit;
            public UIntPtr Affinity;
            public uint PriorityClass, SchedulingClass;
        }
        [StructLayout(LayoutKind.Sequential)]
        private struct ExtendedLimit {
            public BasicLimit Basic;
            public ulong ReadOps, WriteOps, OtherOps, ReadBytes, WriteBytes, OtherBytes;
            public UIntPtr ProcessMemory, JobMemory, PeakProcessMemory, PeakJobMemory;
        }
        [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
        private struct Startup {
            public int Size;
            public IntPtr Reserved, Desktop, Title;
            public uint X, Y, XSize, YSize, XCount, YCount, Fill, Flags;
            public ushort ShowWindow, ReservedSize;
            public IntPtr Reserved2, StdIn, StdOut, StdErr;
        }
        [StructLayout(LayoutKind.Sequential)]
        private struct StartupEx {
            public Startup Base;
            public IntPtr Attributes;
        }
        [StructLayout(LayoutKind.Sequential)]
        private struct ProcessInfo {
            public IntPtr Process, Thread;
            public int ProcessId, ThreadId;
        }
        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern IntPtr CreateJobObjectW(IntPtr attrs, IntPtr name);
        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool SetInformationJobObject(IntPtr job, int cls, ref ExtendedLimit limit, int size);
        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool InitializeProcThreadAttributeList(IntPtr list, int count, int flags, ref IntPtr size);
        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool UpdateProcThreadAttribute(IntPtr list, uint flags, UIntPtr attr, IntPtr value, UIntPtr size, IntPtr previous, IntPtr returned);
        [DllImport("kernel32.dll")]
        private static extern void DeleteProcThreadAttributeList(IntPtr list);
        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern bool CreateProcessW(string app, StringBuilder cmd, IntPtr processAttrs, IntPtr threadAttrs, bool inherit, uint flags, IntPtr env, string dir, ref StartupEx startup, out ProcessInfo info);
        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool GetProcessTimes(IntPtr process, out long created, out long exited, out long kernel, out long user);
        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern uint WaitForSingleObject(IntPtr handle, uint duration);
        [DllImport("kernel32.dll")]
        private static extern bool CloseHandle(IntPtr handle);

        private static Win32Exception Failure(string stage) {
            return new Win32Exception(Marshal.GetLastWin32Error(), stage);
        }
        public OfficeSshProcess(string executable, string command, string directory, string environment) {
            IntPtr attributes = IntPtr.Zero, handles = IntPtr.Zero, env = IntPtr.Zero;
            bool attributesInitialized = false;
            try {
                job = CreateJobObjectW(IntPtr.Zero, IntPtr.Zero);
                if (job == IntPtr.Zero) throw Failure("create Office SSH job");
                ExtendedLimit limit = new ExtendedLimit();
                limit.Basic.Flags = 0x2000; // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
                if (!SetInformationJobObject(job, 9, ref limit, Marshal.SizeOf(typeof(ExtendedLimit))))
                    throw Failure("set Office SSH rollback custody");
                IntPtr bytes = IntPtr.Zero;
                InitializeProcThreadAttributeList(IntPtr.Zero, 1, 0, ref bytes);
                if (bytes == IntPtr.Zero) throw Failure("size Office SSH attributes");
                attributes = Marshal.AllocHGlobal(bytes);
                if (!InitializeProcThreadAttributeList(attributes, 1, 0, ref bytes))
                    throw Failure("initialize Office SSH attributes");
                attributesInitialized = true;
                handles = Marshal.AllocHGlobal(IntPtr.Size);
                Marshal.WriteIntPtr(handles, job);
                if (!UpdateProcThreadAttribute(attributes, 0, new UIntPtr(0x0002000D), handles,
                    new UIntPtr((uint)IntPtr.Size), IntPtr.Zero, IntPtr.Zero))
                    throw Failure("attach Office SSH job at process creation");
                env = Marshal.StringToHGlobalUni(environment);
                StartupEx startup = new StartupEx();
                startup.Base.Size = Marshal.SizeOf(typeof(StartupEx));
                startup.Attributes = attributes;
                ProcessInfo info;
                // EXTENDED_STARTUPINFO_PRESENT | CREATE_UNICODE_ENVIRONMENT | CREATE_NO_WINDOW
                if (!CreateProcessW(executable, new StringBuilder(command), IntPtr.Zero, IntPtr.Zero,
                    false, 0x08080400, env, directory, ref startup, out info))
                    throw Failure("start owned Office SSH child");
                process = info.Process;
                Id = info.ProcessId;
                CloseHandle(info.Thread);
                long created, exited, kernel, user;
                if (!GetProcessTimes(process, out created, out exited, out kernel, out user))
                    throw Failure("read owned Office SSH start time");
                StartUtc = DateTime.FromFileTimeUtc(created).ToString("O");
            } catch {
                Dispose();
                throw;
            } finally {
                if (attributesInitialized) DeleteProcThreadAttributeList(attributes);
                if (attributes != IntPtr.Zero) Marshal.FreeHGlobal(attributes);
                if (handles != IntPtr.Zero) Marshal.FreeHGlobal(handles);
                if (env != IntPtr.Zero) Marshal.FreeHGlobal(env);
            }
        }

        public bool WaitForExit(uint milliseconds) {
            uint result = WaitForSingleObject(process, milliseconds);
            if (result == 0) return true;
            if (result == 258) return false;
            throw Failure("wait for owned Office SSH child");
        }
        public void Dispose() {
            if (job != IntPtr.Zero) { CloseHandle(job); job = IntPtr.Zero; }
            if (process != IntPtr.Zero) {
                uint stopped = WaitForSingleObject(process, 5000);
                CloseHandle(process);
                process = IntPtr.Zero;
                if (stopped != 0) throw new InvalidOperationException("Office SSH child exit unconfirmed");
            }
        }
    }
}
'@
}

function Get-PatrisOfficeReversePlan {
    param([string]$WorkingDirectory)
    $path = if ($InspectReverseSshProfilePath) { $InspectReverseSshProfilePath } else { Join-Path $WorkingDirectory "patris-reverse-ssh.json" }
    if (-not (Test-Path -LiteralPath $path)) { return $null }
    $item = Get-Item -LiteralPath $path -Force
    if ($item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) -or $item.Length -gt 2048) {
        throw "The reverse SSH profile must be a small regular local file."
    }
    $raw = Get-Content -LiteralPath $path -Raw
    if ([regex]::Matches($raw, '"[^"\\]+"\s*:').Count -ne 9) { throw "The reverse SSH profile has an unexpected key count." }
    $profile = $raw | ConvertFrom-Json
    $keys = @($profile.PSObject.Properties.Name)
    $expectedKeys = @("schema","enabled","machine","host","user","ssh_port","remote_port","local_port","ssh_executable_sha256")
    if ($keys.Count -ne $expectedKeys.Count -or @($keys | Where-Object { $_ -cnotin $expectedKeys }).Count -ne 0 -or
        $profile.schema -cne "patris.loopback-reverse-ssh/v1" -or $profile.enabled -isnot [bool] -or
        [string]$profile.machine -notmatch '^[A-Za-z0-9][A-Za-z0-9-]{0,62}$' -or
        [string]$profile.host -notmatch '^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$' -or
        [string]$profile.user -notmatch '^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$' -or
        [string]$profile.ssh_executable_sha256 -cnotmatch '^[0-9a-f]{64}$') {
        throw "The reverse SSH profile is invalid."
    }
    foreach ($port in @($profile.ssh_port,$profile.remote_port,$profile.local_port)) {
        if (($port -isnot [int] -and $port -isnot [long]) -or $port -lt 1 -or $port -gt 65535) { throw "An SSH profile port is invalid." }
    }
    $sshDir = Join-Path $env:SystemRoot "System32\OpenSSH"
    $ssh = Join-Path $sshDir "ssh.exe"
    $keygen = Join-Path $sshDir "ssh-keygen.exe"
    $identity = Join-Path $env:USERPROFILE ".ssh\id_rsa"
    $hosts = Join-Path $env:USERPROFILE ".ssh\known_hosts"
    $hostName = [string]$profile.host
    $peer = "$($profile.user)@$hostName"
    $forward = "127.0.0.1:$($profile.remote_port):127.0.0.1:$($profile.local_port)"
    if ($profile.enabled -or $InspectReverseSshTunnel) {
        if ($env:COMPUTERNAME -ine $profile.machine -or !(Test-Path -LiteralPath $ssh -PathType Leaf) -or
            !(Test-Path -LiteralPath $keygen -PathType Leaf) -or !(Test-Path -LiteralPath $identity -PathType Leaf) -or
            !(Test-Path -LiteralPath $hosts -PathType Leaf) -or
            (Get-FileHash -LiteralPath $ssh -Algorithm SHA256).Hash -ine $profile.ssh_executable_sha256) {
            throw "The reverse SSH workstation, executable or existing identity preimage does not match."
        }
        $pinHost = if ($profile.ssh_port -eq 22) { $hostName } else { "[$hostName]:$($profile.ssh_port)" }
        & $keygen -F $pinHost -f $hosts 2>$null | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "The previously enrolled SSH host pin is not present." }
        Initialize-PatrisOfficeSshJob
    }
    $arguments = @("-F", "none", "-N", "-T", "-p", [string]$profile.ssh_port,
        "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
        "-o", "ConnectTimeout=6", "-o", "ServerAliveInterval=30", "-o", "ServerAliveCountMax=3",
        "-o", "StrictHostKeyChecking=accept-new", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none",
        "-i", $identity, "-R", $forward, $peer)
    $command = (@($ssh) + $arguments | ForEach-Object { ConvertTo-ProcessArgument ([string]$_) }) -join " "
    [pscustomobject]@{
        Enabled = $profile.enabled
        Executable = $ssh
        ExecutableSha256 = [string]$profile.ssh_executable_sha256
        Peer = $peer
        LocalPort = $profile.local_port
        Reverse = $forward
        Arguments = $arguments
        Command = $command
    }
}

function New-PatrisOfficeSshEnvironment {
    # The launcher has imported Patris task credentials. Do not copy them,
    # agents, proxy variables, or any broker/provider credentials into SSH.
    # Win32 OpenSSH resolves machine-wide OpenSSH data before argument
    # handling/log initialization, even with -F none and a pinned user key.
    $keys = @("ALLUSERSPROFILE", "APPDATA", "HOME", "HOMEDRIVE", "HOMEPATH", "LOCALAPPDATA",
        "ProgramData", "SystemDrive", "SystemRoot", "TEMP", "TMP", "USERDOMAIN", "USERNAME", "USERPROFILE", "WINDIR")
    $entries = @("PATH=$env:SystemRoot\System32;$env:SystemRoot\System32\OpenSSH")
    foreach ($key in $keys) {
        $value = [Environment]::GetEnvironmentVariable($key)
        if ($value) { $entries += "$key=$value" }
    }
    (($entries | Sort-Object) -join [char]0) + [char]0 + [char]0
}

function Start-PatrisOfficeSshChild {
    param($Profile, $PatrisProcess, [string]$WorkingDirectory)
    if ($PatrisProcess.HasExited) { return $null }
    $localOwner = @(Get-NetTCPConnection -LocalPort $Profile.LocalPort -State Listen -ErrorAction SilentlyContinue |
        Where-Object { $_.OwningProcess -eq $PatrisProcess.Id -and $_.LocalAddress -in @("0.0.0.0", "127.0.0.1", "::") })
    if ($localOwner.Count -eq 0) { return $null }
    $forwardPattern = [regex]::Escape($Profile.Reverse) + '(?=\s|"|$)'
    $existing = @(Get-CimInstance Win32_Process -Filter "Name='ssh.exe'" |
        Where-Object { $_.CommandLine -match $forwardPattern })
    if ($existing.Count -ne 0) { throw "An existing unowned SSH forward will not be replaced." }
    [Patris.Windows.OfficeSshProcess]::new(
        $Profile.Executable, $Profile.Command, $WorkingDirectory, (New-PatrisOfficeSshEnvironment))
}

function Write-PatrisOfficeSshReceipt {
    param($Profile, $Child, [string]$ReceiptPath, [string]$LauncherStartedUtc)
    $hash = [Security.Cryptography.SHA256]::Create()
    try {
        $fingerprint = [BitConverter]::ToString(
            $hash.ComputeHash([Text.Encoding]::UTF8.GetBytes($Profile.Command))
        ).Replace("-", "").ToLowerInvariant()
    } finally { $hash.Dispose() }
    $temporary = "$ReceiptPath.$PID.tmp"
    try {
        [ordered]@{
            schema = "patris.loopback-reverse-ssh-process/v1"
            pid = $Child.Id
            start_time_utc = $Child.StartUtc
            executable = $Profile.Executable
            executable_sha256 = $Profile.ExecutableSha256
            launcher_pid = $PID
            launcher_start_time_utc = $LauncherStartedUtc
            command_sha256 = $fingerprint
            reverse = $Profile.Reverse
        } | ConvertTo-Json -Compress | Set-Content -LiteralPath $temporary -Encoding utf8
        Move-Item -LiteralPath $temporary -Destination $ReceiptPath -Force
    } finally {
        if (Test-Path -LiteralPath $temporary -PathType Leaf) {
            Remove-Item -LiteralPath $temporary -Force -ErrorAction SilentlyContinue
        }
    }
}

function Get-DefaultProcessStatePath {
    param([Parameter(Mandatory = $true)][string]$ExecutablePath)

    $localAppData = [Environment]::GetFolderPath(
        [Environment+SpecialFolder]::LocalApplicationData
    )
    if ([string]::IsNullOrWhiteSpace($localAppData)) {
        throw "The current user's local application data directory is unavailable."
    }
    $normalizedPath = [IO.Path]::GetFullPath($ExecutablePath).ToUpperInvariant()
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $digest = [BitConverter]::ToString(
            $sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($normalizedPath))
        ).Replace("-", "").ToLowerInvariant()
    } finally {
        $sha.Dispose()
    }
    Join-Path (
        Join-Path $localAppData "AtomicDeploy\PatrisExport\process-state"
    ) ($digest.Substring(0, 32) + ".json")
}

function Get-PatrisEnvironmentNames {
    param([string]$List)
    $result = @($List.Split([char[]]@(","), [StringSplitOptions]::RemoveEmptyEntries) |
        ForEach-Object { $_.Trim() } | Where-Object { $_ })
    if ($result.Count -ne (@($result | Sort-Object -Unique)).Count) {
        throw "Environment variable names must be unique."
    }
    foreach ($name in $result) {
        if ($name -notmatch '^[A-Za-z_][A-Za-z0-9_]*$') { throw "Invalid environment variable name: $name" }
    }
    $result
}

function Assert-PatrisPrivateCredentialItem {
    param([string]$Path, [bool]$Directory)
    $item = Get-Item -LiteralPath $Path -Force
    if ($item.PSIsContainer -ne $Directory -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw "Protected environment custody must use regular local files."
    }
    $sidType = [Security.Principal.SecurityIdentifier]
    $owner = [Security.Principal.WindowsIdentity]::GetCurrent().User
    $acl = Get-Acl -LiteralPath $Path
    if (!$acl.AreAccessRulesProtected -or $acl.GetOwner($sidType).Value -cne $owner.Value) {
        throw "Protected environment custody requires the task user and a non-inherited ACL."
    }
    $externalAllow = @($acl.GetAccessRules($true, $true, $sidType) | Where-Object {
        $_.AccessControlType -eq [Security.AccessControl.AccessControlType]::Allow -and
        $_.IdentityReference.Value -notin @($owner.Value, "S-1-5-18")
    })
    if ($externalAllow.Count -ne 0) { throw "Protected environment custody allows an unrelated principal." }
    if (!$Directory -and ($item.Length -lt 1 -or $item.Length -gt 4096)) {
        throw "Protected environment credential size is invalid."
    }
}

function Read-PatrisProtectedEnvironmentValue {
    param([string]$Directory, [string]$Name)
    if ($Name -notmatch '^[A-Za-z_][A-Za-z0-9_]*$') { throw "Invalid protected environment name." }
    Assert-PatrisPrivateCredentialItem -Path $Directory -Directory $true
    $path = Join-Path $Directory "$Name.dpapi"
    Assert-PatrisPrivateCredentialItem -Path $path -Directory $false
    Add-Type -AssemblyName System.Security
    $clear = $null
    try {
        $clear = [Security.Cryptography.ProtectedData]::Unprotect(
            [IO.File]::ReadAllBytes($path), $null, [Security.Cryptography.DataProtectionScope]::CurrentUser)
        if ($clear.Length -lt 1 -or $clear.Length -gt 1024 -or @($clear | Where-Object { $_ -lt 33 -or $_ -gt 126 }).Count -ne 0) {
            throw "Protected environment credential bytes are invalid."
        }
        [Text.Encoding]::ASCII.GetString($clear)
    } finally { if ($clear) { [Array]::Clear($clear, 0, $clear.Length) } }
}

function ConvertTo-PatrisUtcInstant {
    param([Parameter(Mandatory = $true)][object]$Value)

    # PowerShell 7 can materialize an ISO-8601 JSON string as DateTime. Casting
    # that value back to string drops its Kind and fractional seconds, so a
    # subsequent DateTime.Parse(...).ToUniversalTime() can both shift the
    # instant by the local offset and lose the exact process-start ticks.
    if ($Value -is [DateTimeOffset]) {
        return ([DateTimeOffset]$Value).ToUniversalTime()
    }
    if ($Value -is [DateTime]) {
        return ([DateTimeOffset]::new([DateTime]$Value)).ToUniversalTime()
    }
    return [DateTimeOffset]::Parse(
        [string]$Value,
        [Globalization.CultureInfo]::InvariantCulture,
        [Globalization.DateTimeStyles]::RoundtripKind
    ).ToUniversalTime()
}

function Move-PatrisPreviousBootState {
    param(
        [Parameter(Mandatory = $true)][string]$StatePath,
        [Parameter(Mandatory = $true)][string]$ExecutablePath,
        [Parameter(Mandatory = $true)][DateTimeOffset]$RecordedStart
    )

    try {
        $lastBoot = (Get-CimInstance Win32_OperatingSystem -Property LastBootUpTime -ErrorAction Stop).LastBootUpTime
        if (-not $lastBoot) {
            return $false
        }
        $boot = ConvertTo-PatrisUtcInstant -Value $lastBoot
    } catch {
        # Without boot evidence, retain the original process-state recovery rules.
        return $false
    }
    if ($RecordedStart -ge $boot) {
        return $false
    }

    # A previous-boot PID may already belong to a different process. Check the
    # deployed image independently before allowing a new instance to start.
    $imageName = [IO.Path]::GetFileNameWithoutExtension($ExecutablePath)
    foreach ($candidate in @(Get-Process -Name $imageName -ErrorAction SilentlyContinue)) {
        if (-not $candidate.Path -or
            [IO.Path]::GetFullPath([string]$candidate.Path).Equals(
                $ExecutablePath, [StringComparison]::OrdinalIgnoreCase
            )) {
            throw "A current deployment process is running or could not be identified."
        }
    }

    # The caller holds the state lock. Rename on the same volume so the previous
    # record survives intact and an archive collision cannot overwrite it.
    $archive = "$StatePath.previous-boot-$($boot.UtcTicks)-$([Guid]::NewGuid().ToString('N'))"
    [IO.File]::Move($StatePath, $archive)
    return $true
}

if (-not (Test-Path -LiteralPath $Executable -PathType Leaf)) {
    throw "Patris Export executable not found: $Executable"
}

$workingDirectory = Split-Path -Parent $Executable
if ($InspectReverseSshProfilePath -and !$InspectReverseSshTunnel) {
    throw "An alternate SSH profile path is supported for inspection only."
}
$officeProfile = Get-PatrisOfficeReversePlan -WorkingDirectory $workingDirectory
if ($InspectReverseSshTunnel) {
    if ($null -eq $officeProfile) { throw "No explicit reverse SSH profile is present." }
    [pscustomobject]@{
        Enabled = $officeProfile.Enabled
        Peer = $officeProfile.Peer
        Reverse = $officeProfile.Reverse
        ExecutableSha256 = $officeProfile.ExecutableSha256
        ProcessStarted = $false
    }
    exit 0
}

$names = @(Get-PatrisEnvironmentNames -List $EnvironmentVariableNames)
$protectedNames = @(Get-PatrisEnvironmentNames -List $ProtectedEnvironmentVariableNames)
if (@($protectedNames | Where-Object { $_ -in $names }).Count -ne 0) {
    throw "A protected environment import cannot also be a plain environment import."
}

foreach ($name in $names) {
    $value = [Environment]::GetEnvironmentVariable($name, "User")
    if ([string]::IsNullOrEmpty($value)) {
        $value = [Environment]::GetEnvironmentVariable($name, "Machine")
    }
    if ([string]::IsNullOrEmpty($value)) {
        throw "Required scheduled-task environment variable is unavailable: $name"
    }

    [Environment]::SetEnvironmentVariable($name, $value, "Process")
}
if ($protectedNames.Count -gt 0) {
    $protectedDirectory = Join-Path ([Environment]::GetFolderPath(
        [Environment+SpecialFolder]::LocalApplicationData
    )) "AtomicDeploy\PatrisExport\protected-environment"
    foreach ($name in $protectedNames) {
        try {
            $value = Read-PatrisProtectedEnvironmentValue -Directory $protectedDirectory -Name $name
            [Environment]::SetEnvironmentVariable($name, $value, "Process")
        } finally { $value = $null }
    }
}

$extraArguments = @()
if ($ExtraArgsBase64) {
    try {
        $extraArgsJson = [Text.Encoding]::UTF8.GetString(
            [Convert]::FromBase64String($ExtraArgsBase64)
        )
        $decodedArguments = $extraArgsJson | ConvertFrom-Json
        $extraArguments = @($decodedArguments)
    } catch {
        throw "Scheduled-task extra arguments are not valid encoded JSON."
    }
    foreach ($argument in $extraArguments) {
        if ($argument -isnot [string] -or $argument.IndexOf([char]0) -ge 0 -or $argument -match "[`r`n]") {
            throw "Scheduled-task extra arguments must be strings without nulls or newlines."
        }
    }
}

$arguments = @("serve", $DbPath, "--addr", $Address, "--debounce", $Debounce) + $extraArguments
$startupDiagnosticEnabled = $false
foreach ($arg in $extraArguments) {
    if ($arg -ceq "--") { break }
    if ($arg -ceq "--startup-diagnostic") { $startupDiagnosticEnabled = $true }
    if ($arg -cmatch '^--startup-diagnostic=(.+)$') {
        $startupDiagnosticEnabled = $Matches[1] -in @("1", "t", "true")
    }
}
if (-not $ProcessStatePath) {
    $ProcessStatePath = Get-DefaultProcessStatePath -ExecutablePath $Executable
}
$ProcessStatePath = [IO.Path]::GetFullPath($ProcessStatePath)
$processStateDirectory = [IO.Path]::GetDirectoryName($ProcessStatePath)
New-Item -ItemType Directory -Path $processStateDirectory -Force | Out-Null
$stateLockPath = "$ProcessStatePath.lock"
try {
    $stateLock = [IO.File]::Open(
        $stateLockPath,
        [IO.FileMode]::OpenOrCreate,
        [IO.FileAccess]::ReadWrite,
        [IO.FileShare]::None
    )
} catch [IO.IOException] {
    $win32Code = $_.Exception.HResult -band 0xFFFF
    if ($win32Code -in @(32, 33)) {
        throw "Another scheduled-task launcher owns the deployment process state."
    }
    throw "Scheduled-task process-state storage access is unavailable."
} catch {
    throw "Scheduled-task process-state storage access is unavailable."
}
try {
    if (Test-Path -LiteralPath $ProcessStatePath -PathType Leaf) {
        try {
            $existingState = Get-Content -LiteralPath $ProcessStatePath -Raw | ConvertFrom-Json
            if ([string]$existingState.schema -ne "patris.scheduled-task-process" -or
                [int]$existingState.schema_version -notin @(1, 2) -or
                -not [string]$existingState.executable -or
                -not [IO.Path]::GetFullPath([string]$existingState.executable).Equals(
                    [IO.Path]::GetFullPath($Executable),
                    [StringComparison]::OrdinalIgnoreCase
                )) {
                throw "invalid state"
            }
            $launching = [int]$existingState.schema_version -eq 2 -and [string]$existingState.status -eq "launching"
            if ($launching) {
                if ([int]$existingState.launcher_pid -lt 1 -or -not $existingState.launcher_start_time_utc) {
                    throw "invalid launch reservation"
                }
                $existingStart = ConvertTo-PatrisUtcInstant -Value $existingState.launcher_start_time_utc
            } else {
                if ([int]$existingState.pid -lt 1 -or -not $existingState.start_time_utc) {
                    throw "invalid running state"
                }
                $existingStart = ConvertTo-PatrisUtcInstant -Value $existingState.start_time_utc
            }
            if (-not (Move-PatrisPreviousBootState -StatePath $ProcessStatePath `
                    -ExecutablePath ([IO.Path]::GetFullPath($Executable)) -RecordedStart $existingStart)) {
                if ($launching) {
                    throw "launch reservation requires recovery"
                }
                $existingProcess = Get-Process -Id ([int]$existingState.pid) -ErrorAction SilentlyContinue
                if ($existingProcess) {
                    try {
                        if ($existingProcess.StartTime.ToUniversalTime().Ticks -eq $existingStart.UtcTicks -and
                            [IO.Path]::GetFullPath([string]$existingProcess.Path).Equals(
                                [IO.Path]::GetFullPath($Executable),
                                [StringComparison]::OrdinalIgnoreCase
                            )) {
                            throw "tracked child is already running"
                        }
                    } catch {
                        if (Get-Process -Id ([int]$existingState.pid) -ErrorAction SilentlyContinue) {
                            throw
                        }
                    }
                }
                Remove-Item -LiteralPath $ProcessStatePath -Force -ErrorAction Stop
            }
        } catch {
            throw [InvalidOperationException]::new(
                "Existing scheduled-task process state requires the installer helper's stop or restart action: $ProcessStatePath",
                $_.Exception
            )
        }
    }
} catch {
    $stateLock.Dispose()
    throw
}
$process = $null
$launcherProcess = Get-Process -Id $PID -ErrorAction Stop
$launcherStartedUtc = $launcherProcess.StartTime.ToUniversalTime().ToString("O")
$startedPid = 0
$startedUtc = ""
$stateTempPath = "$ProcessStatePath.$PID.tmp"
$stateOwned = $false
$officeChild = $null
$officeReceipt = "$ProcessStatePath.reverse-ssh.json"
$officeReceiptOwned = $false
$startupCollector = $null

try {
    $launchingState = [ordered]@{
        schema         = "patris.scheduled-task-process"
        schema_version = 2
        status         = "launching"
        launcher_pid   = $PID
        launcher_start_time_utc = $launcherStartedUtc
        executable     = [IO.Path]::GetFullPath($Executable)
    }
    $launchingState | ConvertTo-Json -Compress |
        Set-Content -LiteralPath $stateTempPath -Encoding utf8
    Move-Item -LiteralPath $stateTempPath -Destination $ProcessStatePath -Force
    $stateOwned = $true

    Push-Location $workingDirectory
    try {
        $startInfo = New-Object System.Diagnostics.ProcessStartInfo
        $startInfo.FileName = $Executable
        $startInfo.WorkingDirectory = $workingDirectory
        $startInfo.UseShellExecute = $false
        $startInfo.CreateNoWindow = $true
        $startInfo.Arguments = ($arguments | ForEach-Object {
            ConvertTo-ProcessArgument ([string]$_)
        }) -join " "
        if ($startupDiagnosticEnabled) {
            Initialize-PatrisStartupDiagnosticCollector
            $diagnosticPath = "$ProcessStatePath.startup-$PID-$([Guid]::NewGuid().ToString('N')).jsonl"
            $startupCollector = New-Object Patris.Windows.StartupDiagnosticCollector $diagnosticPath
            $startInfo.RedirectStandardOutput = $true
            $startInfo.RedirectStandardError = $true
        }
        $process = [Diagnostics.Process]::Start($startInfo)
        if (-not $process) {
            throw "Unable to start Patris Export."
        }
        if ($startupCollector) { $startupCollector.Start($process) }
        $startedPid = $process.Id
        $startedUtc = $process.StartTime.ToUniversalTime().ToString("O")
        $runningState = [ordered]@{
            schema         = "patris.scheduled-task-process"
            schema_version = 2
            status         = "running"
            launcher_pid   = $PID
            launcher_start_time_utc = $launcherStartedUtc
            pid            = $startedPid
            start_time_utc = $startedUtc
            executable     = [IO.Path]::GetFullPath($Executable)
        }
        $runningState | ConvertTo-Json -Compress |
            Set-Content -LiteralPath $stateTempPath -Encoding utf8
        Move-Item -LiteralPath $stateTempPath -Destination $ProcessStatePath -Force
        if (!$officeProfile -or !$officeProfile.Enabled) {
            $process.WaitForExit()
        } else {
            $retryClock = [Diagnostics.Stopwatch]::StartNew()
            $retryAt = 0L
            $retryDelay = 5000L
            $childStarted = 0L
            $officeHeld = $false
            while (!$process.WaitForExit(1000)) {
                if ($officeHeld) { continue }
                try {
                    if ($officeChild) {
                        if (!$officeChild.WaitForExit(0)) { continue }
                        $officeChild.Dispose()
                        $officeChild = $null
                        if ($retryClock.ElapsedMilliseconds - $childStarted -gt 120000) { $retryDelay = 5000L }
                        $retryAt = $retryClock.ElapsedMilliseconds + $retryDelay
                        $retryDelay = [Math]::Min(60000L, $retryDelay * 2)
                        continue
                    }
                    if ($retryClock.ElapsedMilliseconds -lt $retryAt) { continue }
                    $officeChild = Start-PatrisOfficeSshChild -Profile $officeProfile -PatrisProcess $process -WorkingDirectory $workingDirectory
                    if (!$officeChild) { continue }
                    $childStarted = $retryClock.ElapsedMilliseconds
                    Write-PatrisOfficeSshReceipt -Profile $officeProfile -Child $officeChild -ReceiptPath $officeReceipt -LauncherStartedUtc $launcherStartedUtc
                    $officeReceiptOwned = $true
                } catch {
                    if ($officeChild) {
                        try { $officeChild.Dispose() }
                        catch {
                            $officeHeld = $true
                            $officeReceiptOwned = $false
                            Write-Warning "Reverse SSH restart is blocked until previous child custody is confirmed."
                        } finally { $officeChild = $null }
                    }
                    Write-Warning "The managed reverse SSH child is held; ordinary Patris delivery is unchanged."
                    $retryAt = $retryClock.ElapsedMilliseconds + $retryDelay
                    $retryDelay = [Math]::Min(60000L, $retryDelay * 2)
                }
            }
        }
        if ($startupCollector -and !$startupCollector.WaitForReceiptDrain()) {
            Write-Warning "Patris startup trace drain was not confirmed."
        }
        exit $process.ExitCode
    } finally {
        Pop-Location
    }
} finally {
    if ($startupCollector) { $startupCollector.Dispose() }
    if ($officeChild) {
        try { $officeChild.Dispose() }
        catch {
            $officeReceiptOwned = $false
            Write-Warning "Reverse SSH child shutdown requires exact owner readback."
        }
    }
    if ($officeReceiptOwned -and (Test-Path -LiteralPath $officeReceipt -PathType Leaf)) {
        try {
            $recorded = Get-Content -LiteralPath $officeReceipt -Raw | ConvertFrom-Json
            if ($recorded.schema -ceq "patris.loopback-reverse-ssh-process/v1" -and
                [int]$recorded.launcher_pid -eq $PID -and $recorded.launcher_start_time_utc -ceq $launcherStartedUtc) {
                Remove-Item -LiteralPath $officeReceipt -Force
            }
        } catch { Write-Warning "The reverse SSH receipt was preserved for readback." }
    }
    if ($process) {
        try {
            try {
                if (-not $process.HasExited) {
                    $process.Kill()
                    $process.WaitForExit()
                }
            } catch {
                if (-not $process.HasExited) {
                    throw
                }
            }
        } finally {
            $process.Dispose()
        }
    }
    if ($stateOwned -and
        (Test-Path -LiteralPath $ProcessStatePath -PathType Leaf)) {
        try {
            $currentState = Get-Content -LiteralPath $ProcessStatePath -Raw | ConvertFrom-Json
            if ([int]$currentState.launcher_pid -eq $PID -and
                (ConvertTo-PatrisUtcInstant -Value $currentState.launcher_start_time_utc).UtcTicks -eq
                (ConvertTo-PatrisUtcInstant -Value $launcherStartedUtc).UtcTicks) {
                Remove-Item -LiteralPath $ProcessStatePath -Force
            }
        } catch {
        }
    }
    if (Test-Path -LiteralPath $stateTempPath -PathType Leaf) {
        Remove-Item -LiteralPath $stateTempPath -Force -ErrorAction SilentlyContinue
    }
    $stateLock.Dispose()
}
