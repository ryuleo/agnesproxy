# AgnesProxy 发布门禁（SRS FR-11.10）
#
# 顺序是有原因的，不要调换：
#   1) genicon    —— 图标先就位，否则后面打出来的 exe 没有托盘图标
#   2) rsrc       —— 资源写进 .syso，必须在 build 之前
#   3) vet        —— 静态问题早于测试暴露，报错信息也更干净
#   4) test -race —— 计数/池的竞态只能在这个模式下抓（NFR-3.1 的门禁）
#   5) build      —— windowsgui + 去符号 + 去路径
#   6) selftest   —— **用刚打出来的 exe 自己跑**，验证的是产物而不是源码
#   7) zip        —— 只在这六步都过了之后才打包
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File build.ps1
#   powershell -ExecutionPolicy Bypass -File build.ps1 -SkipRace   # 本机没装 gcc 时

param(
    [switch]$SkipRace,
    [string]$Version = "0.2.85",
    # 插件编译开关：逗号分隔的 build tags，默认 agnes
    #（官方发布形态）。-Tags "" = 纯壳。
    # 八步门禁里 vet / test / build 三步全部透传该值；打出的包名带 tag 后缀
    #（非默认组合时），避免「纯代理包被当成全量包」装错。
    [string]$Tags = "agnes",
    # 默认 = 仓库的兄弟目录 release/。
    [string]$OutRoot = ""
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
Set-Location $root
if (-not $OutRoot) { $OutRoot = Join-Path (Split-Path -Parent $root) "release" }

# 工具链解析：优先仓库兄弟目录 sdk/（本地固定工具链，产物可复现），没有则用
# PATH 里的同名工具（GitHub Actions / 正常安装的环境）。不再写死任何本机绝对路径。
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
$gcc = Resolve-Tool "gcc" @((Join-Path $sdkRoot "w64devkit/bin/gcc.exe"))
$rsrc = Resolve-Tool "rsrc" @((Join-Path $env:USERPROFILE "go/bin/rsrc.exe"))

function Step($n, $text) { Write-Host "`n=== [$n] $text ===" -ForegroundColor Cyan }
function Fail($text) { Write-Host $text -ForegroundColor Red; exit 1 }

# ---- 1) 图标 ----
Step 1 "生成图标（FR-11.11：不得运行时手拼 ICO）"
# 有设计稿就优先用设计稿；没有就用内置像素画兜底，保证这一步永远能过。
$src = Join-Path $root "design/icon.png"
if (Test-Path $src) {
    & $go run ./cmd/genicon -src $src -out internal/ui
} else {
    & $go run ./cmd/genicon -out internal/ui
}
if ($LASTEXITCODE -ne 0) { Fail "genicon 失败" }
if (-not (Test-Path "internal/ui/tray.ico")) { Fail "internal/ui/tray.ico 未生成" }
if (-not (Test-Path "internal/ui/tray_warn.ico")) { Fail "internal/ui/tray_warn.ico 未生成" }
if (-not (Test-Path "internal/ui/static/icon.png")) { Fail "internal/ui/static/icon.png 未生成" }

# ---- 2) 资源 ----
Step 2 "rsrc 写入资源（图标 + manifest）"
if (-not $rsrc -or -not (Test-Path $rsrc)) {
    Write-Host "未找到 rsrc，尝试 go install ..." -ForegroundColor Yellow
    & $go install github.com/akavel/rsrc@latest
    if ($LASTEXITCODE -ne 0) { Fail "go install rsrc 失败（网络？GOPROXY？）" }
    $gopath = (& $go env GOPATH).Trim()
    $cand = Join-Path $gopath "bin/rsrc.exe"
    if (Test-Path $cand) { $rsrc = $cand }
}
if (-not $rsrc -or -not (Test-Path $rsrc)) { Fail "找不到 rsrc（go install 后仍不可用）" }
& $rsrc -ico internal/ui/tray.ico -o cmd/agnesproxy/rsrc_windows_amd64.syso
if ($LASTEXITCODE -ne 0) { Fail "rsrc 失败" }

# ---- 3) vet ----
Step 3 "go vet ./...  (tags: $Tags)"
$goTags = @()
if ($Tags -and $Tags.Trim() -ne "") { $goTags = @("-tags", $Tags) }
& $go vet @goTags ./...
if ($LASTEXITCODE -ne 0) { Fail "go vet 有报错" }

# ---- 4) test -race ----
Step 4 "go test -race ./...  (tags: $Tags)"
if ($SkipRace) {
    Write-Host "已按 -SkipRace 跳过（警告：NFR-3.1 要求 -race，正式发布不得跳过）" -ForegroundColor Yellow
    & $go test -count=1 @goTags ./...
} else {
    if (-not $gcc -or -not (Test-Path $gcc)) {
        Fail "找不到 gcc（-race 需要 cgo）：请安装 gcc 并加入 PATH，或把 w64devkit 解压到 $sdkRoot，或改用 -SkipRace"
    }
    $env:CGO_ENABLED = "1"
    $env:CC = $gcc
    & $go test -race -count=1 @goTags ./...
}
if ($LASTEXITCODE -ne 0) { Fail "测试失败" }
$env:CGO_ENABLED = "0"

# ---- 5) build ----
Step 5 "编译单文件 exe（windowsgui / 无 cgo / 去符号）"
Write-Host "产物目录: $OutRoot"
$dist = Join-Path $OutRoot "dist"
New-Item -ItemType Directory -Force -Path $dist | Out-Null
$exeName = "agnesproxy.exe"
if ($Tags -ne "agnes") {
    # 非默认组合：exe 与 zip 名带组合后缀，防装错（全量包永远叫 agnesproxy.*）。
    $suffix = $Tags -replace ",", "-" ; if ($suffix -eq "") { $suffix = "shell" }
    $exeName = "agnesproxy-$suffix.exe"
}
$exe = Join-Path $dist $exeName
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = "amd64"
& $go build @goTags -trimpath `
    -ldflags "-s -w -H windowsgui -X main.version=$Version" `
    -o $exe ./cmd/agnesproxy
if ($LASTEXITCODE -ne 0) { Fail "编译失败" }

$sizeMB = [math]::Round((Get-Item $exe).Length / 1MB, 2)
Write-Host "exe 体积: $sizeMB MB"
if ($sizeMB -gt 20) { Fail "体积超过 20MB 红线（FR-11.14）: $sizeMB MB" }

# ---- 6) selftest（跑的是刚打出来的产物）----
Step 5.5 "产物级检查：门面代码必须在 exe 里（0.2.32 事故防线）"
if ($Tags -match "agnes") {
    # 门面 grep 只对含 agnes 的构建有意义（纯壳里没有门面代码）。
    $facadeMark = Select-String -Path $exe -Pattern "已登记任务" -SimpleMatch -Quiet
    if (-not $facadeMark) { Fail "产物里没有门面代码（构建缓存/部署链问题），拒绝出包" }
}
& $exe --selftest
if ($LASTEXITCODE -ne 0) { Fail "自检失败，详见 dist/logs/selftest.json" }
$rep = Join-Path $dist "logs/selftest.json"
if (Test-Path $rep) {
    # 必须显式 UTF8：PS 5.1 的 Get-Content 默认按本地代码页读，
    # 中文 detail 会被读成乱码，ConvertFrom-Json 直接报 ArgumentException。
    $raw  = Get-Content $rep -Raw -Encoding UTF8
    $json = $raw | ConvertFrom-Json
    $okn  = ($json.checks | Where-Object { $_.ok }).Count
    Write-Host ("自检: {0}/{1} 项通过" -f $okn, $json.checks.Count)
    if (-not $json.passed) { Fail "selftest.json 里 passed=false" }
    if ($okn -lt $json.checks.Count) { Fail "selftest 有未通过项" }
    $sizeNote = $json.checks | Where-Object { $_.name -like "*体积*" }
    # 不再回写 selftest.json：PS 5.1 的 Set-Content -Encoding UTF8 会加 BOM，
    # 而 ConvertTo-Json -Depth 4 还会把嵌套结构截断 —— 原始报告保持 Go 写的原样。
}

# ---- 7) 打包 ----
Step 7 "打包 zip"
# 打包必须走一个干净的暂存目录：dist 里还躺着运行时产物
# （state.json / logs/ / *.lock / *.log），那些带着本机的 key 状态与备注，
# 绝不能混进发给别人的 zip。只放两样东西：exe + 说明（v0.2.25 起 key 在 config 密文块里，没有模板文件）。
$stage = Join-Path $OutRoot "_stage"
if (Test-Path $stage) { Remove-Item $stage -Recurse -Force }
New-Item -ItemType Directory -Path $stage | Out-Null
Copy-Item $exe $stage -Force
Copy-Item packaging/README.txt $stage -Force
$exeBase = [IO.Path]::GetFileNameWithoutExtension($exeName)
$zip = Join-Path $OutRoot "$exeBase-$Version-win64.zip"
if (Test-Path $zip) { Remove-Item $zip -Force }
Compress-Archive -Path (Join-Path $stage "*") -DestinationPath $zip -Force
Remove-Item $stage -Recurse -Force
$zipMB = [math]::Round((Get-Item $zip).Length / 1MB, 2)
Write-Host "`n完成: $zip ($zipMB MB)" -ForegroundColor Green
Write-Host "升级方式：退出正在运行的实例，用本包 exe 覆盖旧文件后重新启动（重启不会自动安装新版本）" -ForegroundColor Yellow
