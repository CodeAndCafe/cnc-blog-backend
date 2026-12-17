param(
    [switch]$SkipBuild,
    [switch]$SkipProbe,
    [string]$CaseName = ""
)

$ErrorActionPreference = "Stop"

$CasesDir = $PSScriptRoot
$GoDir = Split-Path -Parent $CasesDir
$BackendDir = Split-Path -Parent $GoDir
$GoAppDir = Join-Path $GoDir "app"
$ServerExe = Join-Path $GoAppDir "bin\server.exe"
$DbResetScript = Join-Path $CasesDir "db-reset.mjs"
$ProbeScript = Join-Path $CasesDir "probe-sse-compress.mjs"

# Match the exact environment used during the Rust ground-truth recording
$env:NODE_ENV = "development"
$env:HOST_NAME = "127.0.0.1"
$env:DATABASE_URL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_go_record"
$env:ACCESS_TOKEN_SECRET = "cnc-blog-go-parity-test-secret-2026"
$env:SESSION_SECRET = "cnc-blog-go-parity-session-secret-2026"
$env:CORS_ORIGIN = "http://localhost:3000,http://localhost:3001"
$env:APP_URL = "http://localhost:3000"
$env:IMAGES_DIR = Join-Path $env:TEMP "cnc-blog-go-record-images"
$env:BACKEND_URL = ""
$env:RAUTHY_ISSUER = ""
$env:RAUTHY_CLIENT_ID = ""
$env:RAUTHY_CLIENT_SECRET = ""
$env:RAUTHY_CALLBACK_URL = ""
$env:LIVEKIT_URL = ""
$env:LIVEKIT_API_KEY = ""
$env:LIVEKIT_API_SECRET = ""
$env:S3_ENDPOINT = ""
$env:S3_PUBLIC_URL = ""
$env:S3_BUCKET = ""
$env:S3_CHAT_BUCKET = ""
$env:S3_REGION = ""
$env:S3_ACCESS_KEY_ID = ""
$env:S3_SECRET_ACCESS_KEY = ""

if (-not $SkipBuild) {
    Write-Host "[1/3] Building Go server binary (CGO_ENABLED=0)..."
    Push-Location $GoAppDir
    try {
        $prevCgo = $env:CGO_ENABLED
        $env:CGO_ENABLED = "0"
        $binDir = Join-Path $GoAppDir "bin"
        if (-not (Test-Path $binDir)) {
            New-Item -ItemType Directory -Force -Path $binDir | Out-Null
        }
        & go build -o $ServerExe ./cmd/server
        $buildExit = $LASTEXITCODE
        $env:CGO_ENABLED = $prevCgo
        if ($buildExit -ne 0) {
            throw "go build failed with exit code $buildExit"
        }
    } finally {
        Pop-Location
    }
}

if (-not (Test-Path $ServerExe)) {
    throw "Go server binary not found at $ServerExe"
}

Write-Host "[2/3] Resetting isolated DB (cnc_blog_go_record) and local IMAGES_DIR..."
& node $DbResetScript
if ($LASTEXITCODE -ne 0) {
    throw "db-reset.mjs failed with exit code $LASTEXITCODE"
}

Write-Host "[3/3] Running go-anything app replay --http against $ServerExe..."
# go-anything parses --build with POSIX shell splitting, so convert backslashes to forward slashes.
$ServerExePosix = $ServerExe -replace '\\', '/'
$replayArgs = @("app", "replay", $BackendDir, "--http", "--build", $ServerExePosix)
if (-not [string]::IsNullOrWhiteSpace($CaseName)) {
    $replayArgs += @("--case", $CaseName)
}
& go-anything @replayArgs
$replayExit = $LASTEXITCODE

$probeExit = 0
if (-not $SkipProbe -and (Test-Path $ProbeScript)) {
    Write-Host "[probe] Resetting DB and running live SSE + compression probe..."
    & node $DbResetScript
    if ($LASTEXITCODE -ne 0) {
        throw "db-reset.mjs before probe failed with exit code $LASTEXITCODE"
    }
    & node $ProbeScript $ServerExe
    $probeExit = $LASTEXITCODE
}

# Verify no stray server.exe remains from this repo
$stray = Get-Process -Name server -ErrorAction SilentlyContinue | Where-Object {
    $_.Path -and ($_.Path -ieq $ServerExe)
}
if ($stray) {
    Write-Warning "Stopping stray server.exe process(es): $($stray.Id -join ', ')"
    $stray | Stop-Process -Force -ErrorAction SilentlyContinue
}

Write-Host "REPLAY_EXIT=$replayExit PROBE_EXIT=$probeExit"
if ($replayExit -ne 0) {
    exit $replayExit
}
exit $probeExit
