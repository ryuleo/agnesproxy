# AgnesProxy Linux 交叉编译（本地从任意平台出包 / GitHub Actions 复用）
#
# 与 build.ps1 的分工：
#   build.ps1      —— Windows 产物门禁（图标 → rsrc → vet → test -race → build → selftest → zip）
#   build-linux.ps1 —— Linux 产物（纯 Go，CGO 关闭，交叉编译即得；无需 rsrc/图标资源）
#
# Linux 版没有 .exe 资源段与托盘图标注册表那套，因此只做「vet（按 linux 口径）→ 交叉编译 → tar.gz」。
# 自检（--selftest）跑的是产物本身，交叉编译产物在当前主机跑不了，故由 CI 在 Linux 上另跑。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File build-linux.ps1
#   powershell -ExecutionPolicy Bypass -File build-linux.ps1 -Version 0.2.84 -Arches amd64
#   pwsh ./build-linux.ps1            # Linux / macOS 上直接跑（GitHub Actions 也走这条）

param(
    [string]$Version = "",
    [string]$Tags = "agnes",
    # 默认两个常见架构：服务器/桌面 amd64、ARM 小主机与树莓派 arm64
    [string[]]$Arches = @("amd64", "arm64"),
    [string]$OutRoot = ""
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
Set-Location $root
if (-not $OutRoot) { $OutRoot = Join-Path (Split-Path -Parent $root) "release" }

# 版本号默认跟随 build.ps1，避免两个脚本各写一份、打出来的包版本对不上。
if (-not $Version) {
    $bp = Get-Content (Join-Path $root "build.ps1") -Raw -Encoding UTF8
    if ($bp -match '\$Version = "([^"]+)"') { $Version = $Matches[1] } else { throw "无法从 build.ps1 读到版本号，请显式传 -Version" }
}

# 工具链解析与 build.ps1 一致：优先仓库兄弟目录 sdk/，没有则用 PATH。
$sdkRoot = Join-Path (Split-Path -Parent $root) "sdk"
function Resolve-Tool([string]$name, [string[]]$candidates) {
    foreach ($c in $candidates) {
        if ($c -and (Test-Path $c)) { return $c }
    }
    $cmd = Get-Command $name -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    return ""
}
$go = Resolve-Tool "go" @((Join-Path $sdkRoot "go/bin/go.exe"))
if (-not $go) { throw "找不到 go：请安装 Go 并加入 PATH，或把 SDK 放到 $sdkRoot" }

function Step($n, $text) { Write-Host "`n=== [$n] $text ===" -ForegroundColor Cyan }
function Fail($text) { Write-Host $text -ForegroundColor Red; exit 1 }

$goTags = @()
if ($Tags -and $Tags.Trim() -ne "") { $goTags = @("-tags", $Tags) }
$base = "agnesproxy"
if ($Tags -ne "agnes") {
    $suffix = $Tags -replace ",", "-" ; if ($suffix -eq "") { $suffix = "shell" }
    $base = "agnesproxy-$suffix"
}

$dist = Join-Path $OutRoot "dist"
New-Item -ItemType Directory -Force -Path $dist | Out-Null

$env:CGO_ENABLED = "0"
$env:GOOS = "linux"

# ---- 1) vet（按 linux 口径；在 Windows 上交叉编译，这是最接近的静态守卫）----
Step 1 "go vet ./... (GOOS=linux, tags: $Tags)"
& $go vet @goTags ./...
if ($LASTEXITCODE -ne 0) { Fail "go vet 有报错" }

# ---- 2) 逐架构编译 ----
foreach ($arch in $Arches) {
    $env:GOARCH = $arch
    $bin = Join-Path $dist "$base-linux-$arch"
    Step 2 "编译 linux/$arch（CGO 关闭 / 去符号）"
    & $go build @goTags -trimpath `
        -ldflags "-s -w -X main.version=$Version" `
        -o $bin ./cmd/agnesproxy
    if ($LASTEXITCODE -ne 0) { Fail "linux/$arch 编译失败" }

    $sizeMB = [math]::Round((Get-Item $bin).Length / 1MB, 2)
    Write-Host "产物: $bin ($sizeMB MB)"

    # ---- 3) 打包 tar.gz（exe 换成可执行文件；说明沿用同一份 README）----
    $stage = Join-Path $OutRoot "_stage-linux"
    if (Test-Path $stage) { Remove-Item $stage -Recurse -Force }
    New-Item -ItemType Directory -Path $stage | Out-Null
    Copy-Item $bin (Join-Path $stage "agnesproxy") -Force
    Copy-Item packaging/README.txt (Join-Path $stage "README.txt") -Force
    # tar 里保留可执行位：Windows 上没有 chmod，解压后需手动 chmod +x（README 有写）
    if (Get-Command chmod -ErrorAction SilentlyContinue) {
        & chmod 755 (Join-Path $stage "agnesproxy")
    }

    $tarball = Join-Path $OutRoot "$base-$Version-linux-$arch.tar.gz"
    if (Test-Path $tarball) { Remove-Item $tarball -Force }
    & tar -czf $tarball -C $stage .
    if ($LASTEXITCODE -ne 0) { Fail "打包 $arch 失败（需要 tar：Windows 10+ 自带）" }
    Remove-Item $stage -Recurse -Force

    $tbMB = [math]::Round((Get-Item $tarball).Length / 1MB, 2)
    Write-Host "完成: $tarball ($tbMB MB)" -ForegroundColor Green
}

# ---- 4) 产物可核验信息（交叉编译跑不起来，至少把构建信息读回来）----
Step 4 "产物构建信息"
foreach ($arch in $Arches) {
    $bin = Join-Path $dist "$base-linux-$arch"
    & $go version -m $bin | Select-String -Pattern "go1|GOARCH|GOOS|main.version|vcs.revision" | ForEach-Object { Write-Host "$arch`: $($_.Line.Trim())" }
}
Write-Host "`nLinux 包已产出在: $OutRoot（agnesproxy-*-linux-*.tar.gz）" -ForegroundColor Green
