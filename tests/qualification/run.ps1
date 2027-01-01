# Run from PowerShell 7 with Go and Docker. Every data object is disposable and
# identified by this invocation's ownership label; existing project data is unused.
[CmdletBinding()]
param(
    [ValidateSet('smoke', 'full')][string]$Mode = 'smoke',
    [string]$OutputDirectory
)
$ErrorActionPreference = 'Stop'
$repo = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../..')).Path
$runId = 'er-m6-' + [guid]::NewGuid().ToString('N').Substring(0, 12)
if (-not $OutputDirectory) { $OutputDirectory = Join-Path $repo "tests/load/results/$runId" }
$outputPath = [IO.Path]::GetFullPath($OutputDirectory)
if (Test-Path -LiteralPath $outputPath) { throw 'Use a new output directory so earlier evidence cannot be overwritten.' }
$null = New-Item -ItemType Directory -Path $outputPath
$binaryPath = Join-Path $outputPath 'bin'
$null = New-Item -ItemType Directory -Path $binaryPath
$ownedIds = [Collections.Generic.List[string]]::new()
$networkId = $null
$failure = $false

function Invoke-Docker {
    param([string[]]$Arguments)
    $result = & docker @Arguments
    if ($LASTEXITCODE -ne 0) { throw "Docker command failed: $($Arguments[0])" }
    return $result
}

function Start-OwnedContainer {
    param([string[]]$Arguments)
    # Record ownership before start: Docker can create a container successfully
    # and then reject its entrypoint or runtime configuration when starting it.
    $id = Invoke-Docker -Arguments (@('create', '--label', "codex.task=$runId", '--network', $networkId, '--cpuset-cpus=0-3') + $Arguments)
    if ($id -notmatch '^[a-f0-9]{64}$') { throw 'Docker returned an invalid container ID.' }
    $ownedIds.Add($id)
    $null = Invoke-Docker -Arguments @('start', $id)
    return $id
}

function Wait-RecordedContainer {
    param([string]$Id, [string]$Name)
    do {
        $state = Invoke-Docker -Arguments @('inspect', $Id) | ConvertFrom-Json
        if ($state[0].State.Running) {
            $samples = Invoke-Docker -Arguments (@('stats', '--no-stream', '--format', '{{json .}}') + $ownedIds.ToArray())
            foreach ($sample in $samples) {
                [pscustomobject]@{at=[DateTime]::UtcNow.ToString('o'); sample=($sample | ConvertFrom-Json)} |
                    ConvertTo-Json -Compress -Depth 5 | Add-Content -LiteralPath (Join-Path $outputPath 'docker-stats.jsonl')
            }
            Start-Sleep -Seconds 5
        }
    } while ($state[0].State.Running)
    & docker logs $Id *> (Join-Path $outputPath "$Name.log")
    if ($LASTEXITCODE -ne 0) { throw 'Unable to collect container log.' }
    $state | ConvertTo-Json -Depth 30 | Set-Content -LiteralPath (Join-Path $outputPath "$Name-container.json")
    return [int]$state[0].State.ExitCode
}

$previousEnvironment = @{}
foreach ($name in @('CGO_ENABLED', 'GOOS', 'GOARCH', 'GOTOOLCHAIN')) { $previousEnvironment[$name] = [Environment]::GetEnvironmentVariable($name) }
Push-Location -LiteralPath $repo
try {
    $env:CGO_ENABLED='0'; $env:GOOS='linux'; $env:GOARCH='amd64'; $env:GOTOOLCHAIN='go1.26.12'
    & go test -c -o (Join-Path $binaryPath 'qualification.test') ./tests/qualification
    if ($LASTEXITCODE -ne 0) { throw 'Qualification test build failed.' }
    & go test -c -o (Join-Path $binaryPath 'load.test') ./tests/load
    if ($LASTEXITCODE -ne 0) { throw 'Original load test build failed.' }
    $source = (& git rev-parse HEAD).Trim()
    if ($LASTEXITCODE -ne 0) { throw 'Unable to identify source revision.' }
    if (& git status --porcelain) { $source += '-dirty' }
    $info = Invoke-Docker -Arguments @('info', '--format', '{{json .}}') | ConvertFrom-Json
    if ($info.NCPU -lt 4 -or $info.MemTotal -lt 7GB) { throw 'Requires at least four Docker CPUs and 7 GiB of Docker memory.' }
    $info | ConvertTo-Json -Depth 20 | Set-Content -LiteralPath (Join-Path $outputPath 'docker-info.json')
    $networkId = Invoke-Docker -Arguments @('network', 'create', '--label', "codex.task=$runId", $runId)
    $pg = Start-OwnedContainer -Arguments @('--network-alias', 'postgres', '--memory=2g', '-e', 'POSTGRES_USER=eventrelay', '-e', 'POSTGRES_PASSWORD=eventrelay', '-e', 'POSTGRES_DB=eventrelay', 'postgres:16-alpine')
    $redis = Start-OwnedContainer -Arguments @('--network-alias', 'redis', '--memory=512m', 'redis:7.2-alpine')
    $ready = $false
    for ($i=0; $i -lt 30; $i++) {
        & docker exec $pg pg_isready -U eventrelay *> $null
        if ($LASTEXITCODE -eq 0) { $ready=$true; break }
        Start-Sleep -Seconds 1
    }
    if (-not $ready) { throw 'Disposable PostgreSQL did not become ready.' }
    $common = @('--memory=4g', '--mount', "type=bind,source=$binaryPath,target=/qualification,readonly", '--mount', "type=bind,source=$outputPath,target=/evidence", '-e', 'EVENTRELAY_TEST_DATABASE_URL=postgres://eventrelay:eventrelay@postgres:5432/eventrelay?sslmode=disable', '-e', 'EVENTRELAY_TEST_REDIS_URL=redis://redis:6379/0')
    $qualification = Start-OwnedContainer -Arguments ($common + @('-e', "EVENTRELAY_M6_QUALIFICATION=$Mode", '-e', 'EVENTRELAY_M6_EVIDENCE=/evidence/qualification.jsonl', '-e', "EVENTRELAY_QUALIFICATION_SOURCE=$source", '--entrypoint', '/qualification/qualification.test', 'redis:7.2-alpine', '-test.v', '-test.timeout=20m', '-test.run=TestM6'))
    Invoke-Docker -Arguments (@('inspect') + $ownedIds.ToArray()) | Set-Content -LiteralPath (Join-Path $outputPath 'containers.json')
    [pscustomobject]@{postgres=(Invoke-Docker -Arguments @('exec',$pg,'postgres','--version'));redis=(Invoke-Docker -Arguments @('exec',$redis,'redis-server','--version'))} |
        ConvertTo-Json | Set-Content -LiteralPath (Join-Path $outputPath 'service-versions.json')
    $qualificationExit = Wait-RecordedContainer -Id $qualification -Name 'qualification'
    # Run the original gate independently even when a new target failed. Never
    # substitute the combined workload's completion counts for this assertion.
    $load = Start-OwnedContainer -Arguments ($common + @('-e', 'EVENTRELAY_LOAD=1', '--entrypoint', '/qualification/load.test', 'redis:7.2-alpine', '-test.v', '-test.timeout=90s', '-test.run=^TestSustainedDelivery$'))
    $loadExit = Wait-RecordedContainer -Id $load -Name 'original-load'
    [pscustomobject]@{source=$source;mode=$Mode;qualification_exit=$qualificationExit;original_load_exit=$loadExit;cpu_set='0-3 shared by all fixtures';memory_limits='driver/app 4 GiB; PostgreSQL 2 GiB; Redis 512 MiB';owned_ids=$ownedIds.ToArray()} |
        ConvertTo-Json -Depth 5 | Set-Content -LiteralPath (Join-Path $outputPath 'summary.json')
    $failure = $qualificationExit -ne 0 -or $loadExit -ne 0
} finally {
    try {
        # Inspect the full IDs and ownership again before destructive Docker calls.
        foreach ($id in $ownedIds) {
            $owned = Invoke-Docker -Arguments @('inspect', $id) | ConvertFrom-Json
            if ($owned[0].Id -ne $id -or $owned[0].Config.Labels.'codex.task' -ne $runId) { throw 'Container ownership mismatch; refusing cleanup.' }
            $null = Invoke-Docker -Arguments @('rm', '-f', '-v', $id)
        }
        if ($networkId) {
            $network = Invoke-Docker -Arguments @('network', 'inspect', $networkId) | ConvertFrom-Json
            if ($network[0].Id -ne $networkId -or $network[0].Labels.'codex.task' -ne $runId) { throw 'Network ownership mismatch; refusing cleanup.' }
            $null = Invoke-Docker -Arguments @('network', 'rm', $networkId)
        }
    } finally {
        Pop-Location
        foreach ($name in $previousEnvironment.Keys) { [Environment]::SetEnvironmentVariable($name, $previousEnvironment[$name]) }
    }
}
Write-Output "Raw evidence: $outputPath"
if ($failure) { throw 'Qualification failed; inspect the retained raw reports. Performance budgets were not changed.' }
