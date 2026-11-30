# NVR Viewer - one-shot setup: installs prerequisites, fetches the code,
# downloads libmpv, builds, runs tests, and starts the app.
#
# Run in PowerShell (as Administrator the first time, to install Go/Git):
#   powershell -NoProfile -ExecutionPolicy Bypass -File setup.ps1
# Options:
#   -SkipTests   do not run go test
#   -NoLaunch    build only, do not start the app
#   -Dir <path>  where to put the source (default: $HOME\NVR)

param(
    [switch]$SkipTests,
    [switch]$NoLaunch,
    [string]$Dir = "$HOME\NVR"
)

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"   # makes Invoke-WebRequest much faster
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$Repo   = "https://github.com/ammarnabileg/NVR.git"
$Branch = "claude/vigilant-galileo-loglk6"
$Tmp    = Join-Path $env:TEMP "nvr-setup"
New-Item -ItemType Directory -Force $Tmp | Out-Null

function Step($msg) { Write-Host "`n==> $msg" -ForegroundColor Cyan }
function Fail($msg) { Write-Host "`nFAILED: $msg" -ForegroundColor Red; exit 1 }

function Refresh-Path {
    $env:Path = [Environment]::GetEnvironmentVariable("Path", "Machine") + ";" +
                [Environment]::GetEnvironmentVariable("Path", "User")
}

function Have($cmd) { [bool](Get-Command $cmd -ErrorAction SilentlyContinue) }

function Is-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    (New-Object Security.Principal.WindowsPrincipal $id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

if (-not [Environment]::Is64BitOperatingSystem) { Fail "Windows x64 is required." }

# ---------------------------------------------------------------- Go
Step "Checking Go"
Refresh-Path
if (-not (Have go)) {
    if (-not (Is-Admin)) { Fail "Go is not installed. Re-run this script as Administrator once." }
    Write-Host "Go not found, downloading latest stable from go.dev..."
    $rel = Invoke-RestMethod "https://go.dev/dl/?mode=json"
    $file = ($rel | Where-Object stable | Select-Object -First 1).files |
            Where-Object { $_.os -eq "windows" -and $_.arch -eq "amd64" -and $_.kind -eq "installer" } |
            Select-Object -First 1
    if (-not $file) { Fail "Could not find a Go installer on go.dev." }
    $msi = Join-Path $Tmp $file.filename
    Invoke-WebRequest "https://go.dev/dl/$($file.filename)" -OutFile $msi
    $hash = (Get-FileHash $msi -Algorithm SHA256).Hash.ToLower()
    if ($hash -ne $file.sha256) { Fail "Go installer checksum mismatch." }
    $p = Start-Process msiexec.exe -ArgumentList "/i `"$msi`" /qn /norestart" -Wait -PassThru
    if ($p.ExitCode -ne 0) { Fail "Go installer exit code $($p.ExitCode)" }
    Refresh-Path
    if (-not (Have go)) { $env:Path += ";C:\Program Files\Go\bin" }
}
go version
if ($LASTEXITCODE -ne 0) { Fail "go is not working." }
$env:GOTOOLCHAIN = "auto"   # lets Go fetch the exact version go.mod requires

# ---------------------------------------------------------------- source
Step "Getting the source code"
$here = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)   # repo root if run from build\windows
if (Test-Path (Join-Path $here "cmd\viewer")) {
    $Dir = $here
    Write-Host "Using the repository this script lives in: $Dir"
    if (Have git) {
        git -C $Dir pull --ff-only
        if ($LASTEXITCODE -ne 0) { Write-Warning "git pull failed; building the existing copy" }
    }
} elseif (Test-Path (Join-Path $Dir "cmd\viewer")) {
    Write-Host "Repository already present: $Dir"
    if (Have git) { git -C $Dir pull --ff-only; if ($LASTEXITCODE -ne 0) { Write-Warning "git pull failed; building the existing copy" } }
} else {
    Refresh-Path
    if (-not (Have git)) {
        if (-not (Is-Admin)) { Fail "Git is not installed. Re-run this script as Administrator once." }
        Write-Host "Git not found, downloading Git for Windows..."
        $gr = Invoke-RestMethod "https://api.github.com/repos/git-for-windows/git/releases/latest" -Headers @{ "User-Agent" = "nvr-setup" }
        $asset = $gr.assets | Where-Object { $_.name -match '^Git-[\d.]+-64-bit\.exe$' } | Select-Object -First 1
        if (-not $asset) { Fail "Could not find the Git installer." }
        $exe = Join-Path $Tmp $asset.name
        Invoke-WebRequest $asset.browser_download_url -OutFile $exe
        $p = Start-Process $exe -ArgumentList "/VERYSILENT /NORESTART /NOCANCEL /SP-" -Wait -PassThru
        if ($p.ExitCode -ne 0) { Fail "Git installer exit code $($p.ExitCode)" }
        Refresh-Path
        if (-not (Have git)) { $env:Path += ";C:\Program Files\Git\cmd" }
    }
    git clone -b $Branch $Repo $Dir
    if ($LASTEXITCODE -ne 0) { Fail "git clone failed (private repo? sign in to GitHub when prompted)." }
}
Set-Location $Dir

# ---------------------------------------------------------------- libmpv
Step "Checking libmpv-2.dll (video engine)"
$native = Join-Path $Dir "build\windows\native"
$dll = Join-Path $native "libmpv-2.dll"
if (Test-Path $dll) {
    Write-Host "Already present."
} else {
    try {
        Write-Host "Downloading libmpv (x64) from the mpv Windows builds (shinchiro/mpv-winbuild-cmake)..."
        $mr = Invoke-RestMethod "https://api.github.com/repos/shinchiro/mpv-winbuild-cmake/releases/latest" -Headers @{ "User-Agent" = "nvr-setup" }
        # plain x86_64 build (not -v3, which needs a newer CPU)
        $asset = $mr.assets | Where-Object { $_.name -match '^mpv-dev-x86_64-\d{8}-git-[0-9a-f]+\.7z$' } | Select-Object -First 1
        if (-not $asset) { throw "no mpv-dev-x86_64 asset in latest release" }
        $arc = Join-Path $Tmp $asset.name
        Invoke-WebRequest $asset.browser_download_url -OutFile $arc
        # standalone 7-Zip extractor (official 7-zip.org)
        $7zr = Join-Path $Tmp "7zr.exe"
        if (-not (Test-Path $7zr)) { Invoke-WebRequest "https://www.7-zip.org/a/7zr.exe" -OutFile $7zr }
        $out = Join-Path $Tmp "mpv-dev"
        & $7zr x $arc "-o$out" -y | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "7zr extraction failed" }
        $found = Get-ChildItem $out -Recurse -Filter "libmpv-2.dll" | Select-Object -First 1
        if (-not $found) { throw "libmpv-2.dll not inside the archive" }
        Copy-Item $found.FullName $dll
        Write-Host "Installed $($asset.name)"
    } catch {
        Write-Warning "Could not get libmpv automatically: $_"
        Write-Warning "The app will start without video. Put libmpv-2.dll manually in $native and re-run."
    }
}

if (-not (Test-Path "$env:WINDIR\System32\vulkan-1.dll")) {
    Write-Warning "vulkan-1.dll is missing: libmpv will not load. Install a GPU driver or the LunarG Vulkan Runtime (https://vulkan.lunarg.com/sdk/home)."
}

# ---------------------------------------------------------------- WebView2 (new UI)
$wv = Get-ItemProperty "HKLM:\SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" -ErrorAction SilentlyContinue
if (-not $wv) { $wv = Get-ItemProperty "HKCU:\Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" -ErrorAction SilentlyContinue }
if (-not $wv -or -not $wv.pv -or $wv.pv -eq "0.0.0.0") {
    Step "Installing Microsoft Edge WebView2 Runtime (needed by the new UI)"
    if (Is-Admin) {
        try {
            $boot = Join-Path $Tmp "MicrosoftEdgeWebview2Setup.exe"
            Invoke-WebRequest "https://go.microsoft.com/fwlink/p/?LinkId=2124703" -OutFile $boot
            Start-Process $boot -ArgumentList "/silent /install" -Wait
        } catch { Write-Warning "WebView2 install failed: $_ . The app will fall back to the classic UI." }
    } else {
        Write-Warning "WebView2 Runtime missing; re-run as Administrator to install it. The app will fall back to the classic UI."
    }
} else { Write-Host "WebView2 Runtime $($wv.pv) present." }

# ---------------------------------------------------------------- tests
if (-not $SkipTests) {
    Step "Running automated tests"
    go test ./...
    if ($LASTEXITCODE -ne 0) { Fail "tests failed (output above). Send it as-is." }
}

# ---------------------------------------------------------------- build
Step "Building"
& (Join-Path $Dir "build\windows\build.ps1")
if (-not $?) { Fail "build failed (output above). Send it as-is." }
$exe = Join-Path $Dir "dist\NVRViewer\NVRViewer.exe"
if (-not (Test-Path $exe)) { Fail "NVRViewer.exe was not produced." }

Step "Done"
Write-Host "App:        $exe"
Write-Host "Probe tool: $(Join-Path $Dir 'dist\NVRViewer\nvrprobe.exe')"
Write-Host "Log file:   $env:APPDATA\NVRViewer\viewer.log"
Write-Host "Example:    cd $(Join-Path $Dir 'dist\NVRViewer')"
Write-Host "            .\nvrprobe.exe -host 192.168.1.100 -user viewer info"

if (-not $NoLaunch) {
    Step "Starting NVR Viewer"
    Start-Process $exe -WorkingDirectory (Split-Path $exe)
}
