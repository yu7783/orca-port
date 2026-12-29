<#
.SYNOPSIS
Windows(x64)の配布物を作る。zip、SHA256SUMS、ISCC があればインストーラー。
.EXAMPLE
pwsh scripts/build.ps1 -Version 0.1.0
#>
[CmdletBinding()]
param(
    [string]$Version = '0.1.0',
    # 更新の署名を確かめる公開鍵(base64)。空なら更新の導入は無効になる
    [string]$UpdatePublicKey = $env:ORCAPORT_UPDATE_PUBKEY,
    [string]$OutDir,
    [switch]$SkipInstaller
)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
if ($PSVersionTable.PSVersion.Major -lt 7) { throw 'PowerShell 7(pwsh)で実行してください' }

if ($Version -notmatch '^\d{1,5}\.\d{1,5}\.\d{1,5}$') { throw "版は x.y.z で指定してください: $Version" }
if ($UpdatePublicKey -and $UpdatePublicKey -notmatch '^[A-Za-z0-9+/]{43}=$') { throw '公開鍵の形式が違います(base64 の32バイト)' }

$root = Split-Path -Parent $PSScriptRoot
if (-not $OutDir) { $OutDir = Join-Path $root 'dist' }
$OutDir = [IO.Path]::GetFullPath($OutDir)
$go = Join-Path $root '.tools\go\bin\go.exe'
if (-not (Test-Path $go)) { $go = (Get-Command go).Source }

function Invoke-Go {
    & $go @args
    if ($LASTEXITCODE -ne 0) { throw "go $($args[0]) が失敗しました" }
}

$stage = Join-Path $OutDir 'stage'
$work = Join-Path ([IO.Path]::GetTempPath()) ("orcaport-build-" + [guid]::NewGuid().ToString('N'))
$zip = Join-Path $OutDir "orcaport-$Version-windows-x64.zip"
$setup = Join-Path $OutDir "OrcaPort-Setup-$Version-win-x64.exe"
$sums = Join-Path $OutDir 'SHA256SUMS'
if (Test-Path $stage) { Remove-Item $stage -Recurse -Force }
foreach ($f in $zip, $setup, $sums, "$sums.sig") { if (Test-Path $f) { Remove-Item $f -Force } }
New-Item -ItemType Directory -Force $stage, $work, (Join-Path $stage 'LICENSES') | Out-Null

$saved = @{}
foreach ($n in 'GOOS', 'GOARCH', 'CGO_ENABLED', 'GOFLAGS') { $saved[$n] = [Environment]::GetEnvironmentVariable($n) }
Push-Location $root
try {
    $env:GOFLAGS = ''
    $icon = Join-Path $root 'cmd\orcaport-tray\icons\app.png'
    $ico = Join-Path $work 'app.ico'

    # まず手元の環境向けに mksyso を作る(対象の環境を指定する前に)
    $mksyso = Join-Path $work 'mksyso.exe'
    $env:GOOS = ''; $env:GOARCH = ''
    Invoke-Go build -o $mksyso ./scripts/mksyso

    $env:GOOS = 'windows'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
    $targets = @(
        @{ Name = 'orcaport'; Flags = "-s -w -X main.version=$Version" },
        @{ Name = 'orcaport-tray'; Flags = "-s -w -H windowsgui -X main.version=$Version" }
    )
    if ($UpdatePublicKey) { $targets[1].Flags += " -X orcaport/internal/update.publicKey=$UpdatePublicKey" }
    # ソースのフォルダには何も書かないよう、作業場所へ写してから作る
    $src = Join-Path $work 'src'
    New-Item -ItemType Directory -Force $src | Out-Null
    Copy-Item (Join-Path $root 'go.mod') $src
    foreach ($d in 'cmd', 'internal', 'web') { Copy-Item (Join-Path $root $d) $src -Recurse }
    foreach ($t in $targets) {
        $name = $t.Name
        $syso = Join-Path $work "$name.syso"
        & $mksyso -version $Version -file "$name.exe" -icon $icon -out $syso -ico $ico
        if ($LASTEXITCODE -ne 0) { throw 'mksyso が失敗しました' }
        # .syso はリンカーが直接読む(-overlay は効かない)ので、写した先に置く
        Copy-Item $syso (Join-Path $src "cmd\$name\rsrc_windows_amd64.syso")
        Push-Location $src
        try { Invoke-Go build -trimpath -buildvcs=false "-ldflags=$($t.Flags)" -o (Join-Path $stage "$name.exe") "./cmd/$name" }
        finally { Pop-Location }
    }

    $goroot = (& $go env GOROOT).Trim()
    $licenses = Join-Path $stage 'LICENSES'
    Copy-Item (Join-Path $goroot 'LICENSE') (Join-Path $licenses 'Go.txt')
    Copy-Item (Join-Path $root 'internal\engineget\LICENSE-llama.cpp.txt') (Join-Path $licenses 'llama.cpp.txt')
    @(
        'Orca Port の実行ファイルには Go の標準ライブラリと実行時が含まれます(Go.txt)。',
        'llama.cpp は同梱していません。利用者の操作で公式の配布元から取得します(llama.cpp.txt)。',
        'CUDA の実行時DLLは再配布していません。取得する場合は NVIDIA の利用条件が適用されます。'
    ) | Set-Content (Join-Path $licenses 'README.txt') -Encoding utf8
    $own = Join-Path $root 'LICENSE'
    if (Test-Path $own) { Copy-Item $own (Join-Path $stage 'LICENSE.txt') }
    else { Write-Warning 'リポジトリに LICENSE がありません。公開する前に決めてください' }
    foreach ($lang in 'ja', 'en') {
        Copy-Item (Join-Path $root "installer\notice-$lang.txt") (Join-Path $stage "README-$lang.txt")
    }

    # 開発機のパスや利用者名が生成物に残っていないか調べる
    $needles = @($root, $env:USERPROFILE, $work, $goroot)
    if ($env:USERNAME -and $env:USERNAME.Length -ge 4) { $needles += $env:USERNAME }
    $patterns = foreach ($n in $needles | Where-Object { $_ } | ForEach-Object { $_; $_.Replace('\', '/') } | Select-Object -Unique) {
        foreach ($enc in [Text.Encoding]::UTF8, [Text.Encoding]::Unicode) {
            @{ Text = $n; Raw = [Text.Encoding]::Latin1.GetString($enc.GetBytes($n)) }
        }
    }
    foreach ($file in Get-ChildItem $stage -Recurse -File) {
        $body = [Text.Encoding]::Latin1.GetString([IO.File]::ReadAllBytes($file.FullName))
        foreach ($p in $patterns) {
            if ($body.IndexOf($p.Raw, [StringComparison]::OrdinalIgnoreCase) -ge 0) {
                throw "$($file.Name) に開発機の情報が含まれています: $($p.Text)"
            }
        }
    }

    # 区切りを / にして zip を作る(更新の展開は \ を含む名前を拒否する)
    Add-Type -AssemblyName System.IO.Compression, System.IO.Compression.FileSystem
    $archive = [IO.Compression.ZipFile]::Open($zip, 'Create')
    try {
        foreach ($file in Get-ChildItem $stage -Recurse -File | Sort-Object FullName) {
            $entry = [IO.Path]::GetRelativePath($stage, $file.FullName).Replace('\', '/')
            [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $file.FullName, $entry) | Out-Null
        }
    }
    finally { $archive.Dispose() }
    $outputs = @($zip)

    if (-not $SkipInstaller) {
        $iscc = @(
            (Get-Command ISCC.exe -ErrorAction SilentlyContinue).Source,
            "$env:LOCALAPPDATA\Programs\Inno Setup 6\ISCC.exe",
            "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe",
            "$env:ProgramFiles\Inno Setup 6\ISCC.exe"
        ) | Where-Object { $_ -and (Test-Path $_) } | Select-Object -First 1
        if ($iscc) {
            & $iscc /Qp "/DAppVersion=$Version" "/DStageDir=$stage" "/DOutputDir=$OutDir" "/DIconFile=$ico" (Join-Path $root 'installer\OrcaPort.iss')
            if ($LASTEXITCODE -ne 0) { throw 'ISCC が失敗しました' }
            $outputs += $setup
        }
        else { Write-Warning 'ISCC(Inno Setup 6)がないので、インストーラーは作りません' }
    }

    $lines = foreach ($f in $outputs) {
        '{0}  {1}' -f (Get-FileHash $f -Algorithm SHA256).Hash.ToLowerInvariant(), (Split-Path -Leaf $f)
    }
    [IO.File]::WriteAllText($sums, ($lines -join "`n") + "`n")
    Write-Host "できました: $OutDir"
    $lines | Write-Host
    if (-not $UpdatePublicKey) { Write-Warning '公開鍵が未設定のため、このビルドは更新の導入が無効です(確認と案内だけ)' }
}
finally {
    Pop-Location
    foreach ($n in $saved.Keys) { [Environment]::SetEnvironmentVariable($n, $saved[$n]) }
    Remove-Item $work -Recurse -Force -ErrorAction SilentlyContinue
}
