[CmdletBinding()]
param(
    [ValidateSet('smoke', 'full')]
    [string]$Mode = 'smoke',

    [switch]$SkipTests
)

$ErrorActionPreference = 'Stop'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$ContainerName = 'bm-judge-test'
$ImageTag = 'barely-metal:local'
$BenchExe = Join-Path $RepoRoot '.bench.exe'
$BenchData = Join-Path $RepoRoot '.benchdata'

if ($Mode -eq 'full') {
    $ModeArgs = @(
        '-users', '1000000',
        '-health', '1000000',
        '-p5-duration', '60s',
        '-p5-warmup', '10s',
        '-p6-files', '12000',
        '-p6-conc-duration', '25s'
    )
} else {
    $ModeArgs = @(
        '-users', '10000',
        '-health', '100000',
        '-p5-duration', '15s',
        '-p5-warmup', '3s',
        '-p6-files', '1000',
        '-p6-conc-duration', '10s'
    )
}

Write-Host "=== Barely Metal Judge-Box Runner (Windows PowerShell 5.1) ==="
Write-Host "Mode: $Mode | SkipTests: $($SkipTests.IsPresent) | Repo: $RepoRoot"

# 1. Verify Docker daemon is running.
$null = docker info 2>&1
if ($LASTEXITCODE -ne 0) {
    Write-Error "Docker daemon is not running or unreachable. Start Docker Desktop and retry."
    exit 1
}

Push-Location $RepoRoot
$exitCode = 0

try {
    # 2. Run unit & race tests inside golang:1.24-bookworm unless -SkipTests.
    if (-not $SkipTests) {
        Write-Host "`n[1/5] Running go test -v -race ./... in golang:1.24-bookworm..."
        docker run --rm -v "${RepoRoot}:/app" -w /app golang:1.24-bookworm go test -v -race ./...
        if ($LASTEXITCODE -ne 0) {
            throw "Unit tests failed with exit code $LASTEXITCODE."
        }
    } else {
        Write-Host "`n[1/5] Skipping unit tests (-SkipTests)."
    }

    # 3. Build Docker image and report image size.
    Write-Host "`n[2/5] Building Docker image $ImageTag..."
    docker build -t $ImageTag .
    if ($LASTEXITCODE -ne 0) {
        throw "docker build failed with exit code $LASTEXITCODE."
    }
    $imgSize = docker images $ImageTag --format "{{.Repository}}:{{.Tag}} -> {{.Size}}"
    Write-Host "Built image: $imgSize"

    # 4. Build native Windows .bench.exe so -container runs `docker restart` on host.
    Write-Host "`n[3/5] Building native Windows .bench.exe via golang:1.24-bookworm..."
    docker run --rm -v "${RepoRoot}:/app" -w /app -e GOOS=windows -e GOARCH=amd64 golang:1.24-bookworm go build -o /app/.bench.exe ./cmd/bench
    if ($LASTEXITCODE -ne 0) {
        throw "Building .bench.exe failed with exit code $LASTEXITCODE."
    }

    # 5. Prepare clean .benchdata directory and remove any leftover container.
    Write-Host "`n[4/5] Launching $ContainerName under exact §3 judge-box limits..."
    $null = docker rm -f $ContainerName 2>&1
    if (Test-Path $BenchData) {
        Remove-Item -Recurse -Force $BenchData
    }
    $null = New-Item -ItemType Directory -Path $BenchData -Force

    docker run -d `
        --name $ContainerName `
        --cpuset-cpus=0 `
        --cpus=1.0 `
        --memory=2g `
        --memory-swap=2g `
        --ulimit nofile=200000 `
        --pids-limit=4096 `
        -p 8080:8080 `
        -v "${BenchData}:/data" `
        $ImageTag
    if ($LASTEXITCODE -ne 0) {
        throw "docker run failed with exit code $LASTEXITCODE."
    }

    # Wait up to 20s for /health to report OK.
    $ready = $false
    for ($i = 0; $i -lt 40; $i++) {
        try {
            $resp = Invoke-WebRequest -Uri 'http://localhost:8080/health' -UseBasicParsing -TimeoutSec 2
            if ($resp.StatusCode -eq 200 -and $resp.Content -eq 'OK') {
                $ready = $true
                break
            }
        } catch {
            Start-Sleep -Milliseconds 500
        }
    }
    if (-not $ready) {
        docker logs $ContainerName
        throw "Container $ContainerName failed to pass GET /health within 20s."
    }

    # 6. Run native host benchmark harness against the judge-box container.
    Write-Host "`n[5/5] Running .bench.exe ($Mode mode)..."
    & $BenchExe -url http://localhost:8080 -container $ContainerName @ModeArgs
    $exitCode = $LASTEXITCODE

    Write-Host "`n=== Container Resource Snapshot (docker stats --no-stream) ==="
    docker stats --no-stream $ContainerName
} finally {
    Write-Host "`nCleaning up container, .bench.exe, and .benchdata..."
    $null = docker rm -f $ContainerName 2>&1
    if (Test-Path $BenchExe) {
        Remove-Item -Force $BenchExe -ErrorAction SilentlyContinue
    }
    if (Test-Path $BenchData) {
        Remove-Item -Recurse -Force $BenchData -ErrorAction SilentlyContinue
    }
    Pop-Location
}

if ($exitCode -ne 0) {
    Write-Error "Benchmark harness exited with code $exitCode."
    exit $exitCode
}

Write-Host "`nJudge-box run ($Mode) completed cleanly."
exit 0
