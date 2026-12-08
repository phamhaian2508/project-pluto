param(
    [string]$Root = ".pluto-network",
    [string]$Node = "",
    [ValidateSet("sequential", "parallel", "occ", "grouped", "predicted-occ")][string]$Executor = "occ",
    [string]$Workers = "auto",
    [long]$ChainId = 0,
    [ValidateSet("", "off", "fixed", "history", "adaptive", "p0", "p1", "p2", "p3")][string]$Checkpoint = "",
    [long]$CheckpointBudgetBytes = -1,
    [long]$CheckpointInterval = 0,
    [string]$CheckpointModel = "",
    [string]$Selection = "",
    [ValidateSet("debug", "info", "error", "none")][string]$LogLevel = "",
    [string]$TimeoutCommit = "",
    [switch]$Rebuild
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
$rootPath = [System.IO.Path]::GetFullPath((Join-Path $repoRoot $Root))
$networkPath = Join-Path $rootPath "network.json"
$manifestPath = Join-Path $rootPath "processes.json"
$binaryDir = Join-Path $rootPath "bin"
$binary = Join-Path $binaryDir "plutod.exe"

# occ là tên chính thức; giữ parallel làm bí danh để không làm hỏng lệnh cũ.
if ($Executor -eq "parallel") { $Executor = "occ" }

if (-not (Test-Path -LiteralPath $networkPath -PathType Leaf)) {
    throw "Pluto validator network not found at $rootPath. Run .\scripts\setup-pluto-network.ps1 first."
}
$network = Get-Content -LiteralPath $networkPath -Raw | ConvertFrom-Json
if ($ChainId -le 0) { $ChainId = [long]$network.evm_chain_id }
if ($ChainId -le 0) { throw "Network EVM chain ID must be positive, got $ChainId." }
$selectedNodes = @($network.nodes)
if ($Node) {
    $selectedNodes = @($selectedNodes | Where-Object { $_.name -eq $Node })
    if ($selectedNodes.Count -ne 1) { throw "Unknown managed network node '$Node'." }
}

$records = @()
if (Test-Path -LiteralPath $manifestPath -PathType Leaf) {
    $old = Get-Content -LiteralPath $manifestPath -Raw | ConvertFrom-Json
    $records = @($old.nodes)
}

$buildRequired = $Rebuild -or -not (Test-Path -LiteralPath $binary -PathType Leaf)
if (-not $buildRequired) {
    $binaryTime = (Get-Item -LiteralPath $binary).LastWriteTimeUtc
    $buildInputs = @()
    foreach ($sourceRoot in @("cmd", "internal")) {
        $sourcePath = Join-Path $repoRoot $sourceRoot
        if (Test-Path -LiteralPath $sourcePath -PathType Container) {
            $buildInputs += Get-ChildItem -LiteralPath $sourcePath -Recurse -File -Filter "*.go"
        }
    }
    foreach ($buildFile in @("go.mod", "go.sum")) {
        $buildPath = Join-Path $repoRoot $buildFile
        if (Test-Path -LiteralPath $buildPath -PathType Leaf) {
            $buildInputs += Get-Item -LiteralPath $buildPath
        }
    }
    $buildRequired = @($buildInputs | Where-Object { $_.LastWriteTimeUtc -gt $binaryTime }).Count -gt 0
    if ($buildRequired) {
        Write-Host "Go sources or dependencies are newer than $binary; rebuilding plutod.exe."
    }
}

if ($buildRequired) {
    foreach ($record in $records) {
        $proc = Get-CimInstance Win32_Process -Filter "ProcessId = $($record.pid)" -ErrorAction SilentlyContinue
        if ($proc -and $proc.ExecutablePath -eq [System.IO.Path]::GetFullPath($record.binary) -and $proc.CommandLine.Contains([System.IO.Path]::GetFullPath($record.home))) {
            throw "Stop managed node '$($record.name)' before rebuilding its executable: .\scripts\stop-pluto-network.ps1"
        }
    }
    New-Item -ItemType Directory -Force -Path $binaryDir | Out-Null
    Push-Location $repoRoot
    try {
        go build -o $binary ./cmd/plutod
        if ($LASTEXITCODE -ne 0) { throw "Building plutod failed with exit code $LASTEXITCODE" }
    }
    finally { Pop-Location }
}

$binaryFullPath = [System.IO.Path]::GetFullPath($binary)
if ($Executor -ne "sequential" -and $Workers -ne "auto") {
    $workerCount = 0
    if (-not [int]::TryParse($Workers, [ref]$workerCount) -or $workerCount -lt 1) {
        throw "Workers must be 'auto' or a positive integer."
    }
}
elseif ($Executor -eq "sequential") {
    $Workers = "1"
}
if ($TimeoutCommit -and $TimeoutCommit -notmatch '^\d+(ms|s|m|h)$') {
    throw "TimeoutCommit must be a positive duration such as 1500ms, 3s, or 1m."
}

foreach ($entry in $selectedNodes) {
    $homeFullPath = [System.IO.Path]::GetFullPath($entry.home)
    $existing = $records | Where-Object { $_.name -eq $entry.name } | Select-Object -First 1
    if ($existing) {
        $proc = Get-CimInstance Win32_Process -Filter "ProcessId = $($existing.pid)" -ErrorAction SilentlyContinue
        if ($proc -and $proc.ExecutablePath -eq $binaryFullPath -and $proc.CommandLine.Contains($homeFullPath)) {
            Write-Host "$($entry.name) is already running (PID $($existing.pid))."
            continue
        }
        $records = @($records | Where-Object { $_.name -ne $entry.name })
    }

    $ethAddress = ([uri]$entry.ethereum_rpc).Authority
    $stdout = Join-Path $rootPath "logs\$($entry.name).out.log"
    $stderr = Join-Path $rootPath "logs\$($entry.name).err.log"
    New-Item -ItemType Directory -Force -Path (Split-Path -Parent $stdout) | Out-Null
    $argumentLine = "--home `"$homeFullPath`" --executor $Executor --workers $Workers --eth-rpc `"$ethAddress`""
    if ($ChainId -gt 0) { $argumentLine += " --chain-id $ChainId" }
    if ($Checkpoint) { $argumentLine += " --checkpoint $Checkpoint" }
    if ($CheckpointBudgetBytes -ge 0) { $argumentLine += " --checkpoint-budget-bytes $CheckpointBudgetBytes" }
    if ($CheckpointInterval -gt 0) { $argumentLine += " --checkpoint-interval $CheckpointInterval" }
    if ($CheckpointModel) { $argumentLine += " --checkpoint-model `"$CheckpointModel`"" }
    if ($Selection) { $argumentLine += " --selection `"$Selection`"" }
    if ($LogLevel) { $argumentLine += " --log-level $LogLevel" }
    if ($TimeoutCommit) { $argumentLine += " --timeout-commit $TimeoutCommit" }
    $process = Start-Process -FilePath $binaryFullPath -ArgumentList $argumentLine -PassThru -WindowStyle Hidden `
        -RedirectStandardOutput $stdout -RedirectStandardError $stderr
    $records += [PSCustomObject]@{
        name = $entry.name
        pid = $process.Id
        home = $homeFullPath
        binary = $binaryFullPath
        executor = $Executor
        workers = $Workers
    }
    Write-Host "Started $($entry.name) (PID $($process.Id)); Ethereum RPC $($entry.ethereum_rpc)"
}

$manifest = [PSCustomObject]@{ nodes = @($records) }
$manifest | ConvertTo-Json -Depth 5 | Set-Content -LiteralPath $manifestPath -Encoding utf8

$expectedChainId = $ChainId
$expectedChainIdHex = "0x" + [Convert]::ToString($expectedChainId, 16)
$ethChainIdBody = '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}'

foreach ($entry in $selectedNodes) {
    $ready = $false
    for ($attempt = 0; $attempt -lt 60; $attempt++) {
        try {
            $status = Invoke-RestMethod -Uri "$($entry.comet_rpc)/status" -TimeoutSec 2
            if ($status.result.sync_info.catching_up) { throw "$($entry.name) is still catching up." }
            $ethInfo = Invoke-RestMethod -Uri $entry.ethereum_rpc -Method Post -ContentType "application/json" -Body $ethChainIdBody -TimeoutSec 2
            if ($ethInfo.error -or [string]$ethInfo.result -ne $expectedChainIdHex) {
                throw "$($entry.name) Ethereum RPC is not ready on chain $expectedChainIdHex."
            }
            $ready = $true
            break
        }
        catch { Start-Sleep -Milliseconds 500 }
    }
    if (-not $ready) {
        if ($Node) { throw "$($entry.name) did not become ready on CometBFT and Ethereum RPC. Read logs under $rootPath\logs." }
        Write-Warning "$($entry.name) RPC is not ready yet. Read logs under $rootPath\logs."
    }
}

if (-not $Node) {
    $networkReady = $false
    $requiredPeers = [Math]::Max(0, $selectedNodes.Count - 1)
    for ($attempt = 0; $attempt -lt 60; $attempt++) {
        try {
            $snapshots = @()
            foreach ($entry in $selectedNodes) {
                $status = Invoke-RestMethod -Uri "$($entry.comet_rpc)/status" -TimeoutSec 2
                if ($status.result.sync_info.catching_up) { throw "$($entry.name) is still catching up." }
                $netInfo = Invoke-RestMethod -Uri "$($entry.comet_rpc)/net_info" -TimeoutSec 2
                if ([int]$netInfo.result.n_peers -lt $requiredPeers) {
                    throw "$($entry.name) has $($netInfo.result.n_peers) P2P peers; expected at least $requiredPeers."
                }
                $ethInfo = Invoke-RestMethod -Uri $entry.ethereum_rpc -Method Post -ContentType "application/json" -Body $ethChainIdBody -TimeoutSec 2
                if ($ethInfo.error -or [string]$ethInfo.result -ne $expectedChainIdHex) {
                    throw "$($entry.name) Ethereum RPC is not ready on chain $expectedChainIdHex."
                }
                $response = Invoke-RestMethod -Uri "$($entry.comet_rpc)/abci_info" -TimeoutSec 2
                $snapshots += [PSCustomObject]@{ Name = $entry.name; Url = $entry.comet_rpc; Height = [long]$response.result.response.last_block_height }
            }
            $commonHeight = [long](($snapshots | Measure-Object -Property Height -Minimum).Minimum)
            if ($commonHeight -lt 1) { throw "The validators have not committed their first block yet." }
            $hashes = @()
            foreach ($snapshot in $snapshots) {
                $commit = Invoke-RestMethod -Uri "$($snapshot.Url)/commit?height=$commonHeight" -TimeoutSec 2
                $hashes += [string]$commit.result.signed_header.header.app_hash
            }
            if (@($hashes | Select-Object -Unique).Count -eq 1) {
                $networkReady = $true
                Write-Host "Validator network ready: Ethereum RPCs respond on chain $expectedChainIdHex, nodes are caught up with at least $requiredPeers peers, and AppHash matches at height $commonHeight."
                break
            }
        }
        catch { }
        Start-Sleep -Milliseconds 500
    }
    if (-not $networkReady) {
        & (Join-Path $PSScriptRoot "stop-pluto-network.ps1") -Root $Root
        throw "All node RPCs started, but validators did not reach a common committed height/AppHash. Managed managed network nodes were stopped; inspect logs under $rootPath\logs."
    }
}

Write-Host "Started executor mode: $Executor; workers: $Workers"
Write-Host "Monitor: .\scripts\pluto-network-dashboard.ps1"
