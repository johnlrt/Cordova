[CmdletBinding()]
param(
    [switch]$DevAllowUnverifiedPrompt,
    [switch]$DevInsecureTransport
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

try {
    [Console]::InputEncoding = New-Object System.Text.UTF8Encoding($false)
    [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
}
catch {}

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot = $null
try {
    $candRoot = (Resolve-Path (Join-Path $ScriptDir "..\..")).Path
    if (Test-Path -LiteralPath (Join-Path $candRoot "node\Cargo.toml") -PathType Leaf) {
        $RepoRoot = $candRoot
    }
}
catch {}

# Untracked user-local state file (never inside git tracked directories)
$AppDataBase = if ($env:APPDATA) { $env:APPDATA } else { Join-Path $env:USERPROFILE "AppData\Roaming" }
$StateDir = Join-Path $AppDataBase "cordova"
$StateFile = Join-Path $StateDir "node-launcher.json"

$WarnVramBytes = [int64](3.5 * 1024 * 1024 * 1024)
$DefaultCatalogModel = "cordova-chat-small-v1"

function Write-Banner {
    param([string]$Title)
    Write-Host ""
    Write-Host "==================================================================" -ForegroundColor Cyan
    Write-Host "  $Title" -ForegroundColor Cyan
    Write-Host "==================================================================" -ForegroundColor Cyan
}

function Write-Ok   { param([string]$m) Write-Host "[OK]  $m" -ForegroundColor Green }
function Write-Warn { param([string]$m) Write-Host "[!]   $m" -ForegroundColor Yellow }
function Write-Err  { param([string]$m) Write-Host "[ERR] $m" -ForegroundColor Red }

function Load-LauncherState {
    if (Test-Path -LiteralPath $StateFile -PathType Leaf) {
        try {
            return (Get-Content -LiteralPath $StateFile -Raw -Encoding UTF8 | ConvertFrom-Json)
        }
        catch {}
    }
    return [PSCustomObject]@{
        server_url = ""
        node_name  = $env:COMPUTERNAME
        ca_cert    = ""
        llama_bin  = ""
        model_id   = $DefaultCatalogModel
    }
}

function Save-LauncherState {
    param([object]$State)
    if (-not (Test-Path -LiteralPath $StateDir)) {
        New-Item -ItemType Directory -Path $StateDir -Force | Out-Null
    }
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    $json = $State | ConvertTo-Json -Depth 5
    [System.IO.File]::WriteAllText($StateFile, $json, $utf8NoBom)
}

function Normalize-ServerUrl {
    param([string]$Raw)
    $s = $Raw.Trim().Trim('"').Trim("'").Trim().TrimEnd('/')
    if (-not $s) { return "" }
    $hadScheme = ($s -match "^https?://")
    if (-not $hadScheme) {
        $s = "https://$s"
    }
    try {
        $u = [System.Uri]$s
        if (-not $hadScheme -and $u.IsDefaultPort) {
            $ub = New-Object System.UriBuilder($u)
            $ub.Port = 8443
            return $ub.Uri.AbsoluteUri.TrimEnd('/')
        }
        return $u.AbsoluteUri.TrimEnd('/')
    }
    catch {
        return $s
    }
}

function Find-CordovaNodeBin {
    $candidates = New-Object System.Collections.Generic.List[string]
    if ($env:CORDOVA_NODE_BIN) { $candidates.Add($env:CORDOVA_NODE_BIN) }
    $candidates.Add((Join-Path $ScriptDir "cordova-node.exe"))
    if ($RepoRoot) {
        $candidates.Add((Join-Path $RepoRoot "release\node\cordova-node.exe"))
        $candidates.Add((Join-Path $RepoRoot "node\target\release\cordova-node.exe"))
        $candidates.Add((Join-Path $RepoRoot "node\target\debug\cordova-node.exe"))
    }
    foreach ($p in $candidates) {
        if ($p -and (Test-Path -LiteralPath $p -PathType Leaf)) { return $p }
    }
    $inPath = Get-Command cordova-node.exe -ErrorAction SilentlyContinue
    if ($inPath) { return $inPath.Source }
    $inPath2 = Get-Command cordova-node -ErrorAction SilentlyContinue
    if ($inPath2) { return $inPath2.Source }
    return $null
}

function Find-LlamaServerBin {
    param([string]$SavedBin)
    $candidates = New-Object System.Collections.Generic.List[string]
    if ($env:LLAMA_SERVER_BIN) { $candidates.Add($env:LLAMA_SERVER_BIN) }
    if ($SavedBin) { $candidates.Add($SavedBin) }
    $candidates.Add((Join-Path $ScriptDir "llama-server.exe"))
    $candidates.Add((Join-Path $ScriptDir "llama\llama-server.exe"))
    $candidates.Add((Join-Path $ScriptDir "models\llama-server.exe"))
    if ($RepoRoot) {
        $candidates.Add((Join-Path $RepoRoot "release\node\llama-server.exe"))
        $candidates.Add((Join-Path $RepoRoot "models\llama-server.exe"))
        $candidates.Add((Join-Path $RepoRoot "llama-server.exe"))
    }
    foreach ($p in $candidates) {
        if ($p -and (Test-Path -LiteralPath $p -PathType Leaf)) { return $p }
    }
    $inPath = Get-Command llama-server.exe -ErrorAction SilentlyContinue
    if ($inPath) { return $inPath.Source }
    $inPath2 = Get-Command llama-server -ErrorAction SilentlyContinue
    if ($inPath2) { return $inPath2.Source }
    return $null
}

function Find-CaCert {
    param([string]$SavedCa)
    $candidates = New-Object System.Collections.Generic.List[string]
    if ($env:CORDOVA_CA_CERT) { $candidates.Add($env:CORDOVA_CA_CERT) }
    if ($SavedCa) { $candidates.Add($SavedCa) }
    $candidates.Add((Join-Path $ScriptDir "ca.crt"))
    $candidates.Add((Join-Path $StateDir "ca.crt"))
    if ($RepoRoot) {
        $candidates.Add((Join-Path $RepoRoot ".local\certs\ca.crt"))
    }
    foreach ($p in $candidates) {
        if ($p -and (Test-Path -LiteralPath $p -PathType Leaf)) { return $p }
    }
    return $null
}

function Show-GpuInfo {
    $nvsmi = Get-Command nvidia-smi -ErrorAction SilentlyContinue
    if ($nvsmi) {
        $prevEap = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            $gpuLine = (& $nvsmi.Source --query-gpu=name,memory.total,driver_version --format=csv,noheader 2>$null) | Select-Object -First 1
            if ($LASTEXITCODE -eq 0 -and $gpuLine) {
                Write-Ok "Обнаружен GPU: $gpuLine"
                return
            }
        }
        catch {}
        finally {
            $ErrorActionPreference = $prevEap
        }
    }
    Write-Warn "nvidia-smi не найден — проверьте драйвер NVIDIA для режима Real GPU (либо используйте Plan B: mock)."
}

function Format-FileSize {
    param([int64]$Bytes)
    if ($Bytes -ge 1073741824) {
        return ("{0:N2} GB" -f ($Bytes / 1073741824.0))
    }
    return ("{0:N0} MB" -f ($Bytes / 1048576.0))
}

function Find-AvailableModels {
    $results = New-Object System.Collections.Generic.List[object]
    $seenPaths = @{}

    $scanDirs = New-Object System.Collections.Generic.List[string]
    $scanDirs.Add((Join-Path $ScriptDir "models"))
    $scanDirs.Add($ScriptDir)
    if ($RepoRoot) {
        $scanDirs.Add((Join-Path $RepoRoot "models"))
    }
    if ($env:LOCALAPPDATA) {
        $scanDirs.Add((Join-Path $env:LOCALAPPDATA "cordova-node\models"))
    }

    foreach ($dir in $scanDirs) {
        if (-not $dir -or -not (Test-Path -LiteralPath $dir -PathType Container)) { continue }
        $files = Get-ChildItem -LiteralPath $dir -Filter "*.gguf" -File -Recurse -Depth 2 -ErrorAction SilentlyContinue
        foreach ($f in $files) {
            $key = $f.FullName.ToLowerInvariant()
            if ($seenPaths.ContainsKey($key)) { continue }
            $seenPaths[$key] = $true
            $results.Add([PSCustomObject]@{
                Label  = $f.Name
                Source = "models/"
                Path   = $f.FullName
                Bytes  = [int64]$f.Length
            })
        }
    }

    # Optional Ollama scan (matches cordova-node auto_detect_gguf logic)
    $ollama = Get-Command ollama -ErrorAction SilentlyContinue
    if ($ollama) {
        $prevEap = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            $listOut = & $ollama.Source list 2>$null
            if ($LASTEXITCODE -eq 0 -and $listOut) {
                foreach ($line in $listOut) {
                    $trimmed = $line.ToString().Trim()
                    if (-not $trimmed) { continue }
                    $modelName = ($trimmed -split "\s+")[0]
                    if (-not $modelName -or $modelName -ieq "NAME") { continue }
                    $mf = & $ollama.Source show $modelName --modelfile 2>$null
                    if ($LASTEXITCODE -ne 0 -or -not $mf) { continue }
                    foreach ($ml in $mf) {
                        if ($ml.ToString() -match "^\s*FROM\s+(.+)$") {
                            $cand = $Matches[1].Trim().Trim('"').Trim("'")
                            if ($cand -and (Test-Path -LiteralPath $cand -PathType Leaf)) {
                                $fi = Get-Item -LiteralPath $cand
                                $key = $fi.FullName.ToLowerInvariant()
                                if (-not $seenPaths.ContainsKey($key)) {
                                    $seenPaths[$key] = $true
                                    $results.Add([PSCustomObject]@{
                                        Label  = $modelName
                                        Source = "ollama"
                                        Path   = $fi.FullName
                                        Bytes  = [int64]$fi.Length
                                    })
                                }
                            }
                            break
                        }
                    }
                }
            }
        }
        catch {}
        finally {
            $ErrorActionPreference = $prevEap
        }
    }

    return @($results | Sort-Object -Property Bytes)
}

function Get-EnrolledStatus {
    param([string]$NodeExe)
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $out = (& $NodeExe status 2>&1 | ForEach-Object {
            if ($_ -is [System.Management.Automation.ErrorRecord]) { $_.Exception.Message } else { $_.ToString() }
        }) -join "`n"
    }
    finally {
        $ErrorActionPreference = $prevEap
    }
    if ($out -match "Enrolled\s+node_id=(\S+)\s+server=(\S+)") {
        return [PSCustomObject]@{
            Enrolled = $true
            NodeId   = $Matches[1]
            Server   = $Matches[2].TrimEnd('/')
            Raw      = $out.Trim()
        }
    }
    return [PSCustomObject]@{
        Enrolled = $false
        NodeId   = ""
        Server   = ""
        Raw      = $out.Trim()
    }
}

function Invoke-NodeLogin {
    param(
        [string]$NodeExe,
        [string]$ServerUrl,
        [string]$NodeName,
        [string]$CaCertPath,
        [bool]$AllowInsecure
    )
    Write-Banner "ПРИВЯЗКА НОДЫ К СЕРВЕРУ (DEVICE-CODE LOGIN)"
    Write-Host "Подключаюсь к $ServerUrl ..." -ForegroundColor Cyan

    $cliArgs = @()
    if ($CaCertPath) {
        $cliArgs += @("--ca-cert", $CaCertPath)
    }
    if ($AllowInsecure) {
        $cliArgs += "--dev-insecure-transport"
    }
    $cliArgs += @("login", "--server", $ServerUrl, "--name", $NodeName)

    $codeShown = $false
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    $loginExitCode = 1
    try {
        & $NodeExe @cliArgs 2>&1 | ForEach-Object {
            $line = if ($_ -is [System.Management.Automation.ErrorRecord]) { $_.Exception.Message } else { $_.ToString() }
            if ((-not $codeShown) -and ($line -match "enter code:\s*([A-Za-z0-9-]+)")) {
                $code = $Matches[1].Trim()
                $codeShown = $true
                Write-Host ""
                Write-Host "  ############################################################" -ForegroundColor Yellow
                Write-Host "  #                                                          #" -ForegroundColor Yellow
                Write-Host ("  #   КОД ПРИВЯЗКИ НОДЫ:    {0,-28}   #" -f $code) -ForegroundColor Green
                Write-Host "  #                                                          #" -ForegroundColor Yellow
                Write-Host "  ############################################################" -ForegroundColor Yellow
                Write-Host "  Откройте дашборд: $ServerUrl/dashboard/nodes" -ForegroundColor Cyan
                Write-Host "  Введите этот код и нажмите «Привязать ноду» (ожидаем подтверждения...)" -ForegroundColor Cyan
                Write-Host ""
            }
            else {
                Write-Host $line
            }
        }
        $loginExitCode = $LASTEXITCODE
    }
    finally {
        $ErrorActionPreference = $prevEap
    }
    if ($loginExitCode -ne 0) {
        throw "cordova-node login завершился с кодом $loginExitCode. Проверьте адрес сервера и ca.crt."
    }
    Write-Ok "Нода успешно привязана к серверу!"
}

# --- Main ---
Write-Banner "CORDOVA NODE LAUNCHER (PC #2 — RTX 3050 4 GB VRAM)"
Show-GpuInfo

$nodeExe = Find-CordovaNodeBin
if (-not $nodeExe) {
    Write-Err "cordova-node.exe не найден!"
    Write-Host "Положите cordova-node.exe рядом со скриптом ($ScriptDir) или соберите:" -ForegroundColor Yellow
    Write-Host "  cd node && cargo build --release --locked -p cordova-node" -ForegroundColor White
    exit 1
}
Write-Ok "Найден cordova-node: $nodeExe"

$state = Load-LauncherState
$savedUrl = if ($state.PSObject.Properties["server_url"]) { [string]$state.server_url } else { "" }
$savedName = if ($state.PSObject.Properties["node_name"] -and $state.node_name) { [string]$state.node_name } else { $env:COMPUTERNAME }
$savedCa = if ($state.PSObject.Properties["ca_cert"]) { [string]$state.ca_cert } else { "" }
$savedLlama = if ($state.PSObject.Properties["llama_bin"]) { [string]$state.llama_bin } else { "" }
$catalogModel = if ($state.PSObject.Properties["model_id"] -and $state.model_id) { [string]$state.model_id } else { $DefaultCatalogModel }

# 1. Prompt only for Server IP/URL (remembered for instant Enter on stage)
Write-Host ""
$defaultPrompt = if ($savedUrl) { $savedUrl } else { "https://192.168.43.1:8443" }
$rawUrl = (Read-Host "IP или URL сервера Cordova (PC #1) [Enter = $defaultPrompt]").Trim()
if (-not $rawUrl) {
    $serverUrl = $defaultPrompt
}
else {
    $serverUrl = Normalize-ServerUrl -Raw $rawUrl
}
if (-not $serverUrl) {
    Write-Err "Некорректный URL сервера."
    exit 1
}
$allowInsecure = $false
if ($serverUrl -match "^http://") {
    if ($DevInsecureTransport) {
        $allowInsecure = $true
        Write-Warn "ВНИМАНИЕ: используется незашифрованный http:// (разрешено флагом -DevInsecureTransport)."
    }
    else {
        Write-Warn "ВНИМАНИЕ: $serverUrl использует незашифрованный HTTP (передача токенов без TLS)."
        $confirmHttp = (Read-Host "Всё равно разрешить небезопасный HTTP (--dev-insecure-transport)? [y/N]").Trim()
        if ($confirmHttp -match "^[yYдД]$") {
            $allowInsecure = $true
        }
        else {
            Write-Err "Отказ: http:// отклонён по умолчанию. Используйте https:// или передайте -DevInsecureTransport."
            exit 1
        }
    }
}
Write-Ok "Сервер: $serverUrl"

# 2. Locate CA certificate for HTTPS
$caCertPath = Find-CaCert -SavedCa $savedCa
if (-not $allowInsecure) {
    if ($caCertPath) {
        Write-Ok "Найден CA-сертификат: $caCertPath"
    }
    else {
        Write-Warn "Файл ca.crt с ПК #1 не найден рядом со скриптом ($ScriptDir\ca.crt)."
        $caInput = (Read-Host "Укажите путь к ca.crt (или Enter, если используется системный TLS)").Trim().Trim('"').Trim("'")
        if ($caInput) {
            if (-not (Test-Path -LiteralPath $caInput -PathType Leaf)) {
                Write-Err "Файл CA не найден: $caInput"
                exit 1
            }
            $caCertPath = (Resolve-Path -LiteralPath $caInput).Path
        }
    }
}

# Save state immediately so next run is 1-key Enter
$state = [PSCustomObject]@{
    server_url = $serverUrl
    node_name  = $savedName
    ca_cert    = if ($caCertPath) { $caCertPath } else { "" }
    llama_bin  = $savedLlama
    model_id   = $catalogModel
}
Save-LauncherState -State $state

# 3. Choose backend mode: Real GPU (llama-server) vs Fallback (mock)
Write-Host ""
Write-Host "Выберите режим работы ноды:" -ForegroundColor Cyan
Write-Host "  [1] Реальный GPU (llama-server + .gguf на RTX 3050 4 GB VRAM)"
Write-Host "  [2] Запасной режим / Plan B (mock backend — без GPU и без GGUF)"
$modeChoice = (Read-Host "Режим [Enter = 1]").Trim()
if (-not $modeChoice) { $modeChoice = "1" }

$selectedMode = "llama"
$selectedGguf = ""
$llamaBin = ""

if ($modeChoice -eq "2") {
    $selectedMode = "mock"
    Write-Warn "Выбран Plan B: mock backend (детерминированный потоковый ответ без весов модели)."
}
else {
    $selectedMode = "llama"
    $llamaBin = Find-LlamaServerBin -SavedBin $savedLlama
    if (-not $llamaBin) {
        Write-Warn "llama-server.exe не найден автоматически."
        $inBin = (Read-Host "Путь к llama-server.exe (или введите 'mock' для Plan B)").Trim().Trim('"').Trim("'")
        if ($inBin -ieq "mock") {
            $selectedMode = "mock"
        }
        elseif ($inBin -and (Test-Path -LiteralPath $inBin -PathType Leaf)) {
            $llamaBin = (Resolve-Path -LiteralPath $inBin).Path
        }
        else {
            Write-Err "Файл llama-server.exe не найден: $inBin"
            exit 1
        }
    }
    if ($selectedMode -eq "llama") {
        Write-Ok "Найден llama-server: $llamaBin"
        $state.llama_bin = $llamaBin
        Save-LauncherState -State $state

        Write-Host ""
        Write-Host "Поиск .gguf моделей (models/ и ollama)..." -ForegroundColor Cyan
        $models = @(Find-AvailableModels)
        if ($models.Count -gt 0) {
            for ($i = 0; $i -lt $models.Count; $i++) {
                $m = $models[$i]
                $sizeStr = Format-FileSize -Bytes $m.Bytes
                $warnTag = ""
                $color = "White"
                if ($m.Bytes -gt $WarnVramBytes) {
                    $warnTag = "  [!] > 3.5 GB — риск OOM на RTX 3050 4 GB VRAM!"
                    $color = "Yellow"
                }
                Write-Host ("  [{0}] {1} ({2}, {3}){4}" -f ($i + 1), $m.Label, $sizeStr, $m.Source, $warnTag) -ForegroundColor $color
            }
            Write-Host "  [0] Указать путь к .gguf вручную"
            $mSel = (Read-Host "Выберите номер модели [Enter = 1]").Trim()
            if (-not $mSel) { $mSel = "1" }
            $idx = 0
            if ([int]::TryParse($mSel, [ref]$idx) -and $idx -ge 1 -and $idx -le $models.Count) {
                $picked = $models[$idx - 1]
                $selectedGguf = $picked.Path
                if ($picked.Bytes -gt $WarnVramBytes) {
                    Write-Warn "ВНИМАНИЕ: Выбранная модель ($(Format-FileSize -Bytes $picked.Bytes)) превышает 3.5 GB."
                    Write-Warn "На RTX 3050 (4 GB VRAM) возможен сброс слоёв в RAM или OOM. Рекомендуется Q4_K_M до ~3.0 GB."
                }
            }
            else {
                $manual = (Read-Host "Путь к файлу .gguf").Trim().Trim('"').Trim("'")
                if (-not $manual -or -not (Test-Path -LiteralPath $manual -PathType Leaf)) {
                    Write-Err "Файл модели не найден: $manual"
                    exit 1
                }
                $selectedGguf = (Resolve-Path -LiteralPath $manual).Path
            }
        }
        else {
            Write-Warn "В models/ и Ollama не найдено ни одного .gguf файла."
            $manual = (Read-Host "Введите путь к .gguf (или 'mock' для переключения на Plan B)").Trim().Trim('"').Trim("'")
            if ($manual -ieq "mock") {
                $selectedMode = "mock"
            }
            elseif ($manual -and (Test-Path -LiteralPath $manual -PathType Leaf)) {
                $selectedGguf = (Resolve-Path -LiteralPath $manual).Path
                $fi = Get-Item -LiteralPath $selectedGguf
                if ($fi.Length -gt $WarnVramBytes) {
                    Write-Warn "ВНИМАНИЕ: Размер модели ($(Format-FileSize -Bytes $fi.Length)) > 3.5 GB — риск OOM на RTX 3050 4 GB VRAM!"
                }
            }
            else {
                Write-Err "Файл модели не найден: $manual"
                exit 1
            }
        }
    }
}

# 4. Check enrollment status; run login if not enrolled or server IP changed
$status = Get-EnrolledStatus -NodeExe $nodeExe
$needLogin = $false
if (-not $status.Enrolled) {
    Write-Warn "Нода ещё не привязана к серверу."
    $needLogin = $true
}
elseif ($status.Server -ine $serverUrl) {
    Write-Warn "Нода была привязана к другому адресу ($($status.Server)), а выбран $serverUrl."
    $re = (Read-Host "Перепривязать к $serverUrl? [Y/n]").Trim()
    if ($re -eq "" -or $re -match "^[yYдД]") {
        $needLogin = $true
    }
}
else {
    Write-Ok "Нода уже привязана: node_id=$($status.NodeId) -> $($status.Server)"
}

if ($needLogin) {
    $nodeName = (Read-Host "Имя ноды в дашборде [Enter = $savedName]").Trim()
    if (-not $nodeName) { $nodeName = if ($savedName) { $savedName } else { "rtx3050-node" } }
    $state.node_name = $nodeName
    Save-LauncherState -State $state
    Invoke-NodeLogin -NodeExe $nodeExe -ServerUrl $serverUrl -NodeName $nodeName -CaCertPath $caCertPath -AllowInsecure $allowInsecure
}

# 5. Launch cordova-node run (fail-closed: dev/insecure flags require explicit CLI flag or confirmation)
$enableUnverifiedPrompt = [bool]$DevAllowUnverifiedPrompt
if (-not $enableUnverifiedPrompt) {
    $confirmDev = (Read-Host "Разрешить непроверенные промпты (--dev-allow-unverified-prompt)? Только для локальной отладки [y/N]").Trim()
    if ($confirmDev -match "^[yYдД]$") {
        $enableUnverifiedPrompt = $true
    }
}

$env:CORDOVA_LOG_LEVEL = "info"
$env:CORDOVA_MAX_CONCURRENCY = "1"
$env:LLAMA_ARG_N_GPU_LAYERS = "99"
if ($caCertPath) {
    $env:CORDOVA_CA_CERT = $caCertPath
}
if ($allowInsecure) {
    $env:CORDOVA_DEV_INSECURE_TRANSPORT = "1"
}
else {
    Remove-Item Env:CORDOVA_DEV_INSECURE_TRANSPORT -ErrorAction SilentlyContinue
}
if ($enableUnverifiedPrompt) {
    $env:CORDOVA_DEV_ALLOW_UNVERIFIED_PROMPT = "1"
}
else {
    Remove-Item Env:CORDOVA_DEV_ALLOW_UNVERIFIED_PROMPT -ErrorAction SilentlyContinue
}

$runArgs = @()
if ($caCertPath) {
    $runArgs += @("--ca-cert", $caCertPath)
}
if ($allowInsecure) {
    $runArgs += "--dev-insecure-transport"
}
$runArgs += @("--max-concurrency", "1", "--log-level", "info", "run")

if ($selectedMode -eq "llama") {
    $runArgs += @(
        "--backend", "llama",
        "--llama-bin", $llamaBin,
        "--llama-model", $selectedGguf,
        "--llama-port", "8081",
        "--llama-ready-timeout-secs", "90",
        "--model", $catalogModel
    )
}
else {
    $runArgs += @(
        "--backend", "mock",
        "--model", $catalogModel
    )
}
if ($enableUnverifiedPrompt) {
    $runArgs += "--dev-allow-unverified-prompt"
}

Write-Banner "ЗАПУСК CORDOVA NODE — ЖИВЫЕ ЛОГИ (Ctrl+C ДЛЯ ОСТАНОВКИ)"
Write-Host "  Режим:         $selectedMode" -ForegroundColor Green
Write-Host "  Сервер:        $serverUrl" -ForegroundColor Green
Write-Host "  Catalog Model: $catalogModel" -ForegroundColor Green
if ($selectedGguf) {
    Write-Host "  GGUF файл:     $selectedGguf" -ForegroundColor White
    Write-Host "  KV-кэш:        --slots --cache-reuse 0 (автоматическая очистка слота после каждого запроса)" -ForegroundColor DarkGray
}
if ($enableUnverifiedPrompt) {
    Write-Host "  Dev-флаг:      --dev-allow-unverified-prompt (явно включён)" -ForegroundColor Yellow
}
if ($allowInsecure) {
    Write-Host "  Транспорт:     --dev-insecure-transport (явно включён)" -ForegroundColor Yellow
}
Write-Host "==================================================================" -ForegroundColor Cyan
Write-Host ""

$prevEap = $ErrorActionPreference
$ErrorActionPreference = "Continue"
try {
    & $nodeExe @runArgs
    $runRc = $LASTEXITCODE
}
finally {
    $ErrorActionPreference = $prevEap
}
exit $runRc
