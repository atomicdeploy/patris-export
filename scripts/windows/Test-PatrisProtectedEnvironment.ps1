param()
$ErrorActionPreference = "Stop"
$root = Join-Path ([IO.Path]::GetTempPath()) ("patris-protected-env-" + [Guid]::NewGuid().ToString("N"))
[void][IO.Directory]::CreateDirectory($root)
$launcher=Join-Path $PSScriptRoot "Run-PatrisExportScheduledTask.ps1"
$installer=Join-Path $PSScriptRoot "Install-PatrisExportScheduledTask.ps1"
$tokens=$null; $errors=$null
$ast=[System.Management.Automation.Language.Parser]::ParseFile($launcher,[ref]$tokens,[ref]$errors)
foreach ($name in @("Assert-PatrisPrivateCredentialItem","Read-PatrisProtectedEnvironmentValue")) {
    $def=$ast.Find({param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name},$true)
    if (!$def) { throw "Missing protected environment read seam." }
    . ([ScriptBlock]::Create($def.Extent.Text))
}

$owner=[Security.Principal.WindowsIdentity]::GetCurrent().User
$system=[Security.Principal.SecurityIdentifier]::new("S-1-5-18")
function Set-FixtureAcl {
    param([string]$Path, [switch]$Directory, [switch]$AllowForeignRead)
    $acl = if ($Directory) { [Security.AccessControl.DirectorySecurity]::new() } else { [Security.AccessControl.FileSecurity]::new() }
    $acl.SetOwner($owner)
    $acl.SetAccessRuleProtection($true,$false)
    foreach ($sid in @($owner,$system)) {
        $acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new(
            $sid,[Security.AccessControl.FileSystemRights]::FullControl,[Security.AccessControl.AccessControlType]::Allow))
    }
    if ($AllowForeignRead) {
        $everyone=[Security.Principal.SecurityIdentifier]::new("S-1-1-0")
        $acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new(
            $everyone,[Security.AccessControl.FileSystemRights]::Read,[Security.AccessControl.AccessControlType]::Allow))
    }
    if ($Directory) { [IO.Directory]::SetAccessControl($Path,$acl) }
    else { [IO.File]::SetAccessControl($Path,$acl) }
}

Set-FixtureAcl -Path $root -Directory
$name="PATRIS_TEST_PRIVATE_READER"
$file=Join-Path $root "$name.dpapi"
$synthetic="fixture-" + [Guid]::NewGuid().ToString("N")
Add-Type -AssemblyName System.Security
$bytes=[Text.Encoding]::ASCII.GetBytes($synthetic)
try {
    $protected=[Security.Cryptography.ProtectedData]::Protect($bytes,$null,[Security.Cryptography.DataProtectionScope]::CurrentUser)
} finally { [Array]::Clear($bytes,0,$bytes.Length) }
[IO.File]::WriteAllBytes($file,$protected)
Set-FixtureAcl -Path $file
if ((Read-PatrisProtectedEnvironmentValue -Directory $root -Name $name) -cne $synthetic) {
    throw "The real CurrentUser protected credential reader returned the wrong fixture value."
}

# Broad plaintext access is rejected even though DPAPI would still decrypt.
$foreignName="PATRIS_TEST_FOREIGN_ACL"
$foreignFile=Join-Path $root "$foreignName.dpapi"
[IO.File]::WriteAllBytes($foreignFile,$protected)
Set-FixtureAcl -Path $foreignFile -AllowForeignRead
$held=$false
try { $null=Read-PatrisProtectedEnvironmentValue -Directory $root -Name $foreignName }
catch { $held=$_.Exception.Message -like "*unrelated principal*" }
if (!$held) { throw "A broad ACL was not rejected by the protected reader." }
[IO.File]::WriteAllBytes($file, [byte[]]@(1,2,3))
$held=$false
try { $null=Read-PatrisProtectedEnvironmentValue -Directory $root -Name $name }
catch { $held=$true }
if (!$held) { throw "A corrupted DPAPI blob failed open." }

$exe=Join-Path $root "patris-export.exe"
[IO.File]::WriteAllBytes($exe, [byte[]]@(0))
$preview=& $installer -Action Preview -DeploymentDirectory $root -ImportProtectedEnvironmentVariable @($name)
if ($preview.Arguments -notmatch "-ProtectedEnvironmentVariableNames\s+$name" -or $preview.Arguments.Contains($synthetic)) {
    throw "Task preview did not carry only a protected name reference."
}
Write-Output "PASS: CurrentUser DPAPI, owner/SYSTEM ACL, broad ACL and corrupt blob held, task preview name-only."
