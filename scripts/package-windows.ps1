# Windows 打包脚本：编译 Go 产品并生成与 Rust 版同名、同结构的发布包
#
# 用法：
#   ./scripts/package-windows.ps1 [-OutputDir dist]
#
# 产物：
#   dist/quickget-windows-x86_64.zip         根目录是 quickget.exe
#   dist/quickget-windows-x86_64.zip.sha256  "<hex>  <文件名>"

param(
    [string]$OutputDir = "dist"
)

$ErrorActionPreference = "Stop"
$rootDir = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
Set-Location $rootDir

function Invoke-Checked([string]$what, [scriptblock]$block) {
    & $block
    if ($LASTEXITCODE -ne 0) { throw "$what failed (exit $LASTEXITCODE)" }
}

function Find-SignTool {
    $found = Get-Command signtool.exe -ErrorAction SilentlyContinue
    if ($found) { return $found.Source }
    $kits = "${env:ProgramFiles(x86)}\Windows Kits\10\bin"
    $tool = Get-ChildItem -Path $kits -Filter signtool.exe -Recurse -ErrorAction SilentlyContinue |
        Where-Object { $_.Directory.Name -eq "x64" } |
        Sort-Object FullName -Descending |
        Select-Object -First 1
    if (-not $tool) { throw "signtool.exe not found; install the Windows SDK" }
    return $tool.FullName
}

$name = "quickget-windows-x86_64"
$stage = Join-Path $OutputDir $name
$zip = Join-Path $OutputDir "$name.zip"
New-Item -ItemType Directory -Force -Path $stage | Out-Null

Write-Host "==> 1/4 生成 Windows 资源（图标、版本信息、清单）" -ForegroundColor Cyan
Invoke-Checked "winres" { go run ./tools/winres }

Write-Host "==> 2/4 编译 GUI 子系统可执行文件" -ForegroundColor Cyan
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = "amd64"
$tags = ""
if (Test-Path "private/baidureverse/reverse.go") {
    $tags = "-tags=baidureverse"
}
if ($tags -ne "") {
    Invoke-Checked "go build" { go build -trimpath $tags -ldflags "-H windowsgui -s -w" -o "$stage/quickget.exe" ./cmd/quickget }
} else {
    Invoke-Checked "go build" { go build -trimpath -ldflags "-H windowsgui -s -w" -o "$stage/quickget.exe" ./cmd/quickget }
}
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED

if ($env:WINDOWS_SIGN_PFX -and $env:WINDOWS_SIGN_PASSWORD) {
    Write-Host "==> 3/4 Authenticode 签名" -ForegroundColor Cyan
    $signtool = Find-SignTool
    Invoke-Checked "signtool sign" {
        & $signtool sign /fd SHA256 /td SHA256 /tr "http://timestamp.digicert.com" `
            /f $env:WINDOWS_SIGN_PFX /p $env:WINDOWS_SIGN_PASSWORD `
            /d "QuickGet" "$stage/quickget.exe"
    }
    Invoke-Checked "signtool verify" { & $signtool verify /pa /v "$stage/quickget.exe" }
} else {
    Write-Host "==> 3/4 未提供签名证书，跳过 Authenticode 签名" -ForegroundColor Yellow
}

Write-Host "==> 4/4 打包与校验和" -ForegroundColor Cyan
foreach ($doc in "README.md", "README_zh.md", "LICENSE") {
    if (Test-Path $doc) { Copy-Item $doc "$stage/" }
}
if (Test-Path $zip) { Remove-Item $zip }
Compress-Archive -Path "$stage/*" -DestinationPath $zip
$hash = (Get-FileHash -Path $zip -Algorithm SHA256).Hash.ToLower()
[System.IO.File]::WriteAllText((Resolve-Path $OutputDir).Path + "\$name.zip.sha256", "$hash  $name.zip`n", (New-Object System.Text.UTF8Encoding $false))
Remove-Item -Recurse -Force $stage
Write-Host "完成: $zip" -ForegroundColor Green
