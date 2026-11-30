# Build NVR Viewer for Windows x64. Run from the repository root in PowerShell.
# Requires: Go (version in go.mod), internet access to proxy.golang.org once.
$ErrorActionPreference = "Stop"
$out = "dist\NVRViewer"
New-Item -ItemType Directory -Force $out | Out-Null

# 1) Embed the application manifest (Common Controls v6 is mandatory for walk,
#    DPI awareness) and version info into a .syso picked up by `go build`.
go install github.com/tc-hib/go-winres@v0.3.3
Push-Location cmd\viewer
& "$(go env GOPATH)\bin\go-winres.exe" make --in ..\..\build\windows\winres\winres.json --arch amd64
if ($LASTEXITCODE -ne 0 -or -not (Test-Path rsrc_windows_amd64.syso)) { Pop-Location; throw "go-winres failed: manifest not embedded (the UI cannot start without it)" }
Pop-Location

# 2) Build (pure Go, no cgo: SQLite = modernc.org/sqlite, libmpv loaded at runtime).
$env:GOOS = "windows"; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
go build -trimpath -ldflags "-H windowsgui -s -w" -o "$out\NVRViewer.exe" .\cmd\viewer
go build -trimpath -o "$out\nvrprobe.exe" .\cmd\nvrprobe
# Same app with a console window: shows panics/errors directly (diagnostics only).
go build -trimpath -o "$out\NVRViewer-debug.exe" .\cmd\viewer

# 3) Native video engine: copy libmpv-2.dll (x64) next to the exe.
#    Source: https://mpv.io/installation/ -> Windows builds (e.g. shinchiro
#    "mpv-dev-x86_64-*.7z" which contains libmpv-2.dll). Put it in build\windows\native\.
$dll = "build\windows\native\libmpv-2.dll"
if (Test-Path $dll) { Copy-Item $dll $out } else { Write-Warning "libmpv-2.dll missing: app will start, video disabled" }
Write-Host "Output: $out"
