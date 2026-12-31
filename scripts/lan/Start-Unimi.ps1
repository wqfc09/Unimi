[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidateNotNullOrEmpty()][string]$Distro,
    [string]$LinuxUser
)
$ErrorActionPreference = "Stop"
$wsl = Join-Path ([Environment]::SystemDirectory) "wsl.exe"
$wslArgs = @("--distribution", $Distro)
$helperArgs = @("--distro", $Distro)
if ($LinuxUser) {
    $wslArgs += @("--user", $LinuxUser)
    $helperArgs += @("--user", $LinuxUser)
}
$linuxPath = & $wsl @wslArgs --cd / --exec /usr/bin/printenv HOME
if ($LASTEXITCODE -ne 0 -or !$linuxPath -or $linuxPath -is [array] -or $linuxPath -notmatch '^/[^\r\n"]+$') {
    throw "Cannot read WSL HOME. Check the distribution and user."
}
$basePath = "$linuxPath/.unimi-lan"
$helperArgs += @("--home", "$basePath/Home", "--unimi", "$basePath/bin/unimi")
$helper = Join-Path $PSScriptRoot "unimi-wsl-helper.exe"
$tray = Join-Path $PSScriptRoot "UnimiTray.exe"
& $helper status @helperArgs | Out-Null
if ($LASTEXITCODE -ne 0) { throw "Start ~/.unimi-lan/lan serve in WSL first." }
if (Get-Process -Name UnimiTray -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $tray }) {
    throw "UnimiTray is already running from this folder."
}
& $tray @helperArgs
