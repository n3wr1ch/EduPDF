param(
  [switch]$WasmOnly
)

$ErrorActionPreference = "Stop"
$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..")
$OutDir = Join-Path $RepoRoot "build\wasm"
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$GoRoot = (& go env GOROOT).Trim()
if (-not $GoRoot) {
  throw "go env GOROOT returned empty"
}
$WasmExec = Join-Path $GoRoot "lib\wasm\wasm_exec.js"
if (-not (Test-Path $WasmExec)) {
  throw "wasm_exec.js not found at $WasmExec"
}
Copy-Item -Force $WasmExec (Join-Path $OutDir "wasm_exec.js")

$JpegliDir = (& go list -m -f '{{.Dir}}' github.com/gen2brain/jpegli).Trim()
if (-not $JpegliDir) {
  throw "Could not locate github.com/gen2brain/jpegli module"
}
Copy-Item -Force (Join-Path $JpegliDir "lib\jpegli.wasm.gz") (Join-Path $OutDir "jpegli.wasm.gz")

$LicenseParts = @()
foreach ($rel in @("LICENSE", "lib\LICENSE.jpegli")) {
  $p = Join-Path $JpegliDir $rel
  if (Test-Path $p) {
    $LicenseParts += (Get-Content -Raw $p)
  }
}
if ($LicenseParts.Count -gt 0) {
  Set-Content -Path (Join-Path $OutDir "LICENSE_JPEGLI.txt") -Value ($LicenseParts -join "`n---`n") -Encoding UTF8
}

$WasmPath = Join-Path $OutDir "edupdf.wasm"
$WasmGzPath = Join-Path $OutDir "edupdf.wasm.gz"

Push-Location $RepoRoot
try {
  $prevGOOS = $env:GOOS
  $prevGOARCH = $env:GOARCH
  $env:GOOS = "js"
  $env:GOARCH = "wasm"
  try {
    & go build -ldflags="-s -w" -o $WasmPath ./cmd/edupdf-wasm
    if ($LASTEXITCODE -ne 0) {
      throw "go build ./cmd/edupdf-wasm failed with exit code $LASTEXITCODE"
    }
  } finally {
    $env:GOOS = $prevGOOS
    $env:GOARCH = $prevGOARCH
  }
} finally {
  Pop-Location
}

$inStream = [System.IO.File]::OpenRead($WasmPath)
try {
  $outStream = [System.IO.File]::Create($WasmGzPath)
  try {
    $gzStream = New-Object System.IO.Compression.GzipStream($outStream, [System.IO.Compression.CompressionLevel]::Optimal)
    try {
      $inStream.CopyTo($gzStream)
    } finally {
      $gzStream.Dispose()
    }
  } finally {
    $outStream.Dispose()
  }
} finally {
  $inStream.Dispose()
}

$rawMB = [math]::Round((Get-Item $WasmPath).Length / 1MB, 2)
$gzMB = [math]::Round((Get-Item $WasmGzPath).Length / 1MB, 2)
$jpegliKB = [math]::Round((Get-Item (Join-Path $OutDir "jpegli.wasm.gz")).Length / 1KB, 1)
Write-Host ("Built edupdf.wasm: {0} MB raw -> {1} MB gzip | jpegli.wasm.gz: {2} KB" -f $rawMB, $gzMB, $jpegliKB)

if (-not $WasmOnly) {
  $FrontendDir = Join-Path $RepoRoot "frontend"
  Push-Location $FrontendDir
  try {
    & npm run build:web
    if ($LASTEXITCODE -ne 0) {
      throw "npm run build:web failed with exit code $LASTEXITCODE"
    }
  } finally {
    Pop-Location
  }
}
