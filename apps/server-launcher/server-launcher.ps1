[CmdletBinding()]
param()

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

try {
    [Console]::InputEncoding = New-Object System.Text.UTF8Encoding($false)
    [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
}
catch {}

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RootDir = (Resolve-Path (Join-Path $ScriptDir "..\..")).Path
Set-Location $RootDir

$LocalDir = Join-Path $RootDir ".local"
$CertsDir = Join-Path $LocalDir "certs"
$CaKeyPath = Join-Path $CertsDir "ca.key"
$CaCrtPath = Join-Path $CertsDir "ca.crt"
$SrvKeyPath = Join-Path $CertsDir "server.key"
$SrvCrtPath = Join-Path $CertsDir "server.crt"
$DevEnvPath = Join-Path $LocalDir "dev.env"

$ComposeFiles = @(
    "infra/compose.yaml",
    "infra/compose.dev.yaml",
    "infra/compose.lan.yaml"
)

function Write-Banner {
    param([string]$Title)
    Write-Host ""
    Write-Host "==================================================================" -ForegroundColor Cyan
    Write-Host "  $Title" -ForegroundColor Cyan
    Write-Host "==================================================================" -ForegroundColor Cyan
}

function Write-Ok {
    param([string]$Message)
    Write-Host "[OK] $Message" -ForegroundColor Green
}

function Write-Warn {
    param([string]$Message)
    Write-Host "[!]  $Message" -ForegroundColor Yellow
}

function Write-Err {
    param([string]$Message)
    Write-Host "[ERR] $Message" -ForegroundColor Red
}

function Test-Prerequisites {
    if (-not (Get-Command docker -ErrorAction SilentlyContinue)) {
        throw "Docker CLI не найден. Установите Docker Desktop и запустите его."
    }
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        & docker compose version *> $null
        $composeRc = $LASTEXITCODE
        if ($composeRc -ne 0) {
            throw "Требуется Docker Compose v2 ('docker compose'). Обновите Docker Desktop."
        }
        & docker info *> $null
        $infoRc = $LASTEXITCODE
        if ($infoRc -ne 0) {
            throw "Docker daemon не запущен. Откройте Docker Desktop и дождитесь статуса Engine running."
        }
    }
    finally {
        $ErrorActionPreference = $prevEap
    }
    foreach ($f in $ComposeFiles) {
        $full = Join-Path $RootDir $f
        if (-not (Test-Path -LiteralPath $full -PathType Leaf)) {
            throw "Отсутствует обязательный файл Compose: $f"
        }
    }
}

function Get-LanIPv4Candidates {
    $candidates = New-Object System.Collections.Generic.List[object]

    try {
        $adapters = Get-NetAdapter -ErrorAction Stop | Where-Object { $_.Status -eq "Up" }
        $adapterMap = @{}
        foreach ($ad in $adapters) {
            $adapterMap[$ad.ifIndex] = $ad
        }

        $ips = Get-NetIPAddress -AddressFamily IPv4 -ErrorAction Stop | Where-Object {
            $_.IPAddress -and
            $_.IPAddress -notlike "127.*" -and
            $_.IPAddress -notlike "169.254.*" -and
            $_.PrefixOrigin -ne "WellKnown"
        }

        foreach ($ipObj in $ips) {
            if (-not $adapterMap.ContainsKey($ipObj.InterfaceIndex)) { continue }
            $ad = $adapterMap[$ipObj.InterfaceIndex]
            $desc = "$($ad.Name) $($ad.InterfaceDescription)"
            if ($desc -match "Hyper-V|vEthernet|WSL|Docker|VMware|VirtualBox|Loopback|Tailscale|ZeroTier|WireGuard|TAP|TUN|Bluetooth|Npcap") {
                continue
            }
            $score = 50
            if ($desc -match "Wi-Fi|WiFi|Wireless|WLAN|802\.11|Беспровод") {
                $score = 100
            }
            elseif ($desc -match "Ethernet|LAN|Realtek|Intel|Killer") {
                $score = 80
            }
            $candidates.Add([PSCustomObject]@{
                IP    = $ipObj.IPAddress
                Name  = $ad.Name
                Score = $score
            })
        }
    }
    catch {
        # Fallback below
    }

    if ($candidates.Count -eq 0) {
        try {
            $sock = New-Object System.Net.Sockets.Socket(
                [System.Net.Sockets.AddressFamily]::InterNetwork,
                [System.Net.Sockets.SocketType]::Dgram,
                [System.Net.Sockets.ProtocolType]::Udp
            )
            try {
                $sock.Connect("1.1.1.1", 53)
                $localEp = [System.Net.IPEndPoint]$sock.LocalEndPoint
                $ipStr = $localEp.Address.IPAddressToString
                if ($ipStr -and $ipStr -notlike "127.*" -and $ipStr -notlike "169.254.*") {
                    $candidates.Add([PSCustomObject]@{
                        IP    = $ipStr
                        Name  = "default-route"
                        Score = 60
                    })
                }
            }
            finally {
                $sock.Dispose()
            }
        }
        catch {}
    }

    $sorted = @($candidates | Sort-Object -Property @{ Expression = "Score"; Descending = $true }, @{ Expression = "IP"; Ascending = $true })
    $unique = New-Object System.Collections.Generic.List[object]
    $seen = @{}
    foreach ($item in $sorted) {
        if (-not $seen.ContainsKey($item.IP)) {
            $seen[$item.IP] = $true
            $unique.Add($item)
        }
    }
    return @($unique)
}

function Get-PrimaryLanIP {
    $cands = @(Get-LanIPv4Candidates)
    if ($cands.Count -gt 0) {
        return $cands[0].IP
    }
    return "127.0.0.1"
}

function Find-OpenSSL {
    $cmd = Get-Command openssl -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    $gitOpenSsl = @(
        "C:\Program Files\Git\usr\bin\openssl.exe",
        "C:\Program Files\Git\mingw64\bin\openssl.exe",
        "C:\Program Files (x86)\Git\usr\bin\openssl.exe"
    )
    foreach ($p in $gitOpenSsl) {
        if (Test-Path -LiteralPath $p -PathType Leaf) { return $p }
    }
    return $null
}

function New-RandomHex32 {
    $bytes = New-Object byte[] 32
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $rng.GetBytes($bytes)
    }
    finally {
        $rng.Dispose()
    }
    return ([System.BitConverter]::ToString($bytes) -replace "-", "").ToLowerInvariant()
}

function Test-ServerCertHasIPs {
    param(
        [string]$CertPath,
        [string[]]$RequiredIPs
    )
    if (-not (Test-Path -LiteralPath $CertPath -PathType Leaf)) { return $false }
    try {
        $x509 = New-Object System.Security.Cryptography.X509Certificates.X509Certificate2($CertPath)
        try {
            $sanText = ""
            foreach ($ext in $x509.Extensions) {
                if ($ext.Oid.Value -eq "2.5.29.17") {
                    $sanText = $ext.Format($true)
                    break
                }
            }
            if (-not $sanText) { return $false }
            if ($sanText -notmatch "localhost") { return $false }
            foreach ($ip in $RequiredIPs) {
                if ($ip -and ($sanText -notmatch ("(?<![0-9.])" + [regex]::Escape($ip) + "(?![0-9.])"))) {
                    return $false
                }
            }
            return $true
        }
        finally {
            $x509.Dispose()
        }
    }
    catch {
        return $false
    }
}

function Set-RestrictedFileAcl {
    param([string]$Path)
    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) { return }
    try {
        $currentUser = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
        & icacls.exe $Path /inheritance:r /grant:r "${currentUser}:(F)" "SYSTEM:(F)" "BUILTIN\Administrators:(F)" *> $null
    }
    catch {}
}

function Ensure-LanTlsCerts {
    param([string[]]$LanIPs)

    if (-not (Test-Path -LiteralPath $CertsDir)) {
        New-Item -ItemType Directory -Path $CertsDir -Force | Out-Null
    }

    $allIPs = New-Object System.Collections.Generic.List[string]
    $allIPs.Add("127.0.0.1")
    foreach ($ip in $LanIPs) {
        if ($ip -and $ip -ne "127.0.0.1" -and (-not $allIPs.Contains($ip))) {
            $allIPs.Add($ip)
        }
    }

    $needCa = (-not (Test-Path -LiteralPath $CaCrtPath -PathType Leaf)) -or (-not (Test-Path -LiteralPath $CaKeyPath -PathType Leaf))
    $needServer = $needCa -or (-not (Test-Path -LiteralPath $SrvCrtPath -PathType Leaf)) -or (-not (Test-Path -LiteralPath $SrvKeyPath -PathType Leaf))
    if (-not $needServer) {
        if (-not (Test-ServerCertHasIPs -CertPath $SrvCrtPath -RequiredIPs $allIPs.ToArray())) {
            Write-Warn "Текущий server.crt не содержит LAN IP ($($allIPs -join ', ')) в SAN — переподписываем server.crt тем же CA..."
            $needServer = $true
        }
    }

    if (-not $needCa -and -not $needServer) {
        Write-Ok "TLS-сертификаты в .local/certs/ актуальны для SAN: localhost, $($allIPs -join ', ')"
        return
    }

    $sanParts = @("DNS:localhost")
    foreach ($ip in $allIPs) {
        $sanParts += "IP:$ip"
    }
    $sanLine = $sanParts -join ","
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)

    $opensslExe = Find-OpenSSL
    if ($opensslExe) {
        $tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("cordova-tls-" + [System.Guid]::NewGuid().ToString("N"))
        New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null
        $prevPathConv = $env:MSYS_NO_PATHCONV
        $env:MSYS_NO_PATHCONV = "1"
        try {
            $caExtPath = Join-Path $tmpDir "ca.ext"
            $srvExtPath = Join-Path $tmpDir "server.ext"
            $csrPath = Join-Path $tmpDir "server.csr"

            [System.IO.File]::WriteAllText($caExtPath, @(
                "[req]",
                "distinguished_name=dn",
                "x509_extensions=v3_ca",
                "prompt=no",
                "[dn]",
                "CN=Cordova Local Dev CA",
                "[v3_ca]",
                "basicConstraints=critical,CA:TRUE",
                "keyUsage=critical,keyCertSign,cRLSign",
                "subjectKeyIdentifier=hash"
            ) -join "`n", $utf8NoBom)

            [System.IO.File]::WriteAllText($srvExtPath, @(
                "basicConstraints=CA:FALSE",
                "keyUsage=digitalSignature,keyEncipherment",
                "extendedKeyUsage=serverAuth",
                "subjectAltName=$sanLine"
            ) -join "`n", $utf8NoBom)

            $prevEap = $ErrorActionPreference
            $ErrorActionPreference = "Continue"
            try {
                if ($needCa) {
                    & $opensslExe req -x509 -newkey rsa:2048 -nodes -days 3650 `
                        -config $caExtPath -keyout $CaKeyPath -out $CaCrtPath *> $null
                    if ($LASTEXITCODE -ne 0) { throw "Не удалось создать локальный CA (ca.crt)" }
                    Set-RestrictedFileAcl -Path $CaKeyPath
                    Write-Ok "Создан локальный Dev CA: $CaCrtPath"
                }

                $cn = if ($LanIPs.Count -gt 0 -and $LanIPs[0]) { $LanIPs[0] } else { "localhost" }
                & $opensslExe req -newkey rsa:2048 -nodes `
                    -keyout $SrvKeyPath -out $csrPath -subj "/CN=$cn" *> $null
                if ($LASTEXITCODE -ne 0) { throw "Не удалось создать CSR для server.crt" }

                & $opensslExe x509 -req -in $csrPath -CA $CaCrtPath -CAkey $CaKeyPath -CAcreateserial `
                    -out $SrvCrtPath -days 365 -sha256 -extfile $srvExtPath *> $null
                if ($LASTEXITCODE -ne 0) { throw "Не удалось подписать server.crt локальным CA" }
                Set-RestrictedFileAcl -Path $SrvKeyPath
                Write-Ok "Подписан server.crt с SAN: $sanLine"
            }
            finally {
                $ErrorActionPreference = $prevEap
            }
        }
        finally {
            $env:MSYS_NO_PATHCONV = $prevPathConv
            Remove-Item -LiteralPath $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
        }
    }
    else {
        Write-Warn "Локальный openssl не найден — генерируем сертификаты через Docker (alpine)..."
        $cn = if ($LanIPs.Count -gt 0 -and $LanIPs[0]) { $LanIPs[0] } else { "localhost" }
        $needCaFlag = if ($needCa) { "1" } else { "0" }
        $shellCmd = @"
set -e
apk add --no-cache openssl >/dev/null
cat > /tmp/ca.ext <<'EOF'
[req]
distinguished_name=dn
x509_extensions=v3_ca
prompt=no
[dn]
CN=Cordova Local Dev CA
[v3_ca]
basicConstraints=critical,CA:TRUE
keyUsage=critical,keyCertSign,cRLSign
subjectKeyIdentifier=hash
EOF
cat > /tmp/srv.ext <<'EOF'
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=$sanLine
EOF
if [ "$needCaFlag" = "1" ]; then
  openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -config /tmp/ca.ext -keyout /certs/ca.key -out /certs/ca.crt >/dev/null 2>&1
fi
openssl req -newkey rsa:2048 -nodes -keyout /certs/server.key -out /tmp/server.csr -subj "/CN=$cn" >/dev/null 2>&1
openssl x509 -req -in /tmp/server.csr -CA /certs/ca.crt -CAkey /certs/ca.key -CAcreateserial -out /certs/server.crt -days 365 -sha256 -extfile /tmp/srv.ext >/dev/null 2>&1
chmod 644 /certs/ca.crt /certs/server.crt /certs/server.key
chmod 600 /certs/ca.key
"@
        $prevPathConv = $env:MSYS_NO_PATHCONV
        $prevEap = $ErrorActionPreference
        $env:MSYS_NO_PATHCONV = "1"
        $ErrorActionPreference = "Continue"
        try {
            & docker run --rm -v "${CertsDir}:/certs" alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e sh -c $shellCmd
            if ($LASTEXITCODE -ne 0) { throw "Не удалось сгенерировать сертификаты через alpine/openssl контейнер" }
            Write-Ok "Сертификаты в .local/certs/ обновлены для SAN: $sanLine"
        }
        finally {
            $ErrorActionPreference = $prevEap
            $env:MSYS_NO_PATHCONV = $prevPathConv
        }
    }
}

function Ensure-LanDevEnv {
    if (-not (Test-Path -LiteralPath $LocalDir)) {
        New-Item -ItemType Directory -Path $LocalDir -Force | Out-Null
    }
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)

    if (-not (Test-Path -LiteralPath $DevEnvPath -PathType Leaf)) {
        $lines = @(
            "# Auto-generated local development configuration (never used in production).",
            "# Empty PUBLIC_ORIGIN in DEV_MODE=1 allows both https://localhost:8443 and https://<LAN-IP>:8443.",
            "PUBLIC_ORIGIN=",
            "MONERO_NETWORK=stagenet",
            "DEV_MODE=1",
            "DEV_INSECURE_COOKIES=0",
            ("TOKENIZER_SECRET=" + (New-RandomHex32)),
            ("API_KEY_PEPPER=" + (New-RandomHex32)),
            ("NODE_SECRET_MASTER_KEY=" + (New-RandomHex32)),
            ""
        )
        [System.IO.File]::WriteAllText($DevEnvPath, ($lines -join "`n"), $utf8NoBom)
        Set-RestrictedFileAcl -Path $DevEnvPath
        Write-Ok "Создан файл dev-секретов: .local/dev.env (PUBLIC_ORIGIN пустой для LAN + localhost)"
        return
    }

    # Preserve existing secrets (so existing accounts, API keys and enrolled nodes keep working),
    # but clear hardcoded localhost PUBLIC_ORIGIN so LAN clients pass CSRF Origin & node enrollment origin checks.
    $raw = [System.IO.File]::ReadAllText($DevEnvPath)
    if ($raw -match "(?m)^PUBLIC_ORIGIN=\S+") {
        $updated = [regex]::Replace($raw, "(?m)^PUBLIC_ORIGIN=.*$", "PUBLIC_ORIGIN=")
        [System.IO.File]::WriteAllText($DevEnvPath, $updated, $utf8NoBom)
        Set-RestrictedFileAcl -Path $DevEnvPath
        Write-Ok "Обновлён .local/dev.env: PUBLIC_ORIGIN очищен для работы и по LAN IP, и по localhost (секреты сохранены)"
    }
    else {
        Set-RestrictedFileAcl -Path $DevEnvPath
        Write-Ok "Используется существующий .local/dev.env (секреты сохранены)"
    }
}

function Invoke-LanCompose {
    param([string[]]$ComposeArgs)
    $argsList = @("--env-file", ".local/dev.env")
    foreach ($f in $ComposeFiles) {
        $argsList += @("-f", $f)
    }
    $argsList += $ComposeArgs
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        & docker compose @argsList
        return $LASTEXITCODE
    }
    finally {
        $ErrorActionPreference = $prevEap
    }
}

function Show-StatusAndEndpoints {
    $cands = @(Get-LanIPv4Candidates)
    $primaryIp = if ($cands.Count -gt 0) { $cands[0].IP } else { "127.0.0.1" }

    Write-Banner "CORDOVA SERVER (PC #1) — СТАТУС И АДРЕСА"
    Write-Host ""
    Write-Host "  ГЛАВНЫЙ АДРЕС ДЛЯ ПК #2 И ПК #3 (Wi-Fi / LAN):" -ForegroundColor Yellow
    Write-Host "    >>>  https://${primaryIp}:8443  <<<" -ForegroundColor Green
    Write-Host ""
    if ($cands.Count -gt 1) {
        Write-Host "  Другие активные IPv4-адреса:" -ForegroundColor DarkGray
        for ($i = 1; $i -lt $cands.Count; $i++) {
            Write-Host "    - https://$($cands[$i].IP):8443  ($($cands[$i].Name))" -ForegroundColor DarkGray
        }
        Write-Host ""
    }
    Write-Host "  Локально на этом ПК:   https://localhost:8443"
    Write-Host "  CA-сертификат (скопируйте на ПК #2 и ПК #3):" -ForegroundColor Yellow
    Write-Host "    $CaCrtPath" -ForegroundColor White
    Write-Host ""
    Write-Host "  Статус сервисов Docker Compose:" -ForegroundColor Cyan

    if (Test-Path -LiteralPath $DevEnvPath -PathType Leaf) {
        $psArgs = @("--env-file", ".local/dev.env")
        foreach ($f in $ComposeFiles) { $psArgs += @("-f", $f) }
        $psArgs += @("ps", "-a", "--format", "table {{.Service}}\t{{.State}}\t{{.Status}}\t{{.Ports}}")
        $prevEap = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            & docker compose @psArgs
        }
        finally {
            $ErrorActionPreference = $prevEap
        }
    }
    else {
        Write-Warn "Стек ещё не инициализирован (.local/dev.env не создан)."
    }

    Write-Host ""
    Write-Host "  Подсказка: если ПК #2/ПК #3 не видят порт 8443, разрешите входящий TCP 8443" -ForegroundColor DarkGray
    Write-Host "  в Брандмауэре Windows для сети Wi-Fi (Профиль: Частная/Private)." -ForegroundColor DarkGray
}

function Start-CordovaServer {
    param([switch]$ForceRecreate)

    Write-Banner "ЗАПУСК CORDOVA SERVER (LAN + DEV_MODE=1)"
    $cands = @(Get-LanIPv4Candidates)
    $ips = @($cands | ForEach-Object { $_.IP })
    if ($ips.Count -eq 0) {
        Write-Warn "Не найден внешний Wi-Fi/LAN IPv4 — используется 127.0.0.1. Подключите ПК к точке доступа телефона и перезапустите."
    }
    else {
        Write-Ok "Обнаружен LAN IPv4: $($ips[0]) ($($cands[0].Name))"
    }

    Ensure-LanTlsCerts -LanIPs $ips
    Ensure-LanDevEnv

    Write-Host ""
    Write-Host "Проверка конфигурации Docker Compose..." -ForegroundColor Cyan
    $rc = Invoke-LanCompose @("config", "-q")
    if ($rc -ne 0) {
        throw "Ошибка конфигурации Docker Compose (код $rc)."
    }

    Write-Host "Сборка и запуск сервисов (redis, kafka, tokenizer, server, frontend, nginx)..." -ForegroundColor Cyan
    $upArgs = @("up", "-d", "--build", "--wait")
    if ($ForceRecreate) {
        $upArgs += "--force-recreate"
    }
    $rc = Invoke-LanCompose $upArgs
    if ($rc -ne 0) {
        Write-Err "Запуск Docker Compose завершился с ошибкой (код $rc). Последние логи:"
        $null = Invoke-LanCompose @("ps", "-a")
        $null = Invoke-LanCompose @("logs", "--no-color", "--tail=60")
        return
    }

    # Reload nginx in case server.crt was re-signed for a new hotspot IP while nginx was running
    $null = Invoke-LanCompose @("restart", "nginx")
    Write-Ok "Стек Cordova запущен и прошёл healthcheck!"
    Show-StatusAndEndpoints
}

function Stop-CordovaServer {
    Write-Banner "ОСТАНОВКА CORDOVA SERVER"
    if (-not (Test-Path -LiteralPath $DevEnvPath -PathType Leaf)) {
        Write-Warn "Файл .local/dev.env отсутствует — нечего останавливать."
        return
    }
    $rc = Invoke-LanCompose @("down")
    if ($rc -eq 0) {
        Write-Ok "Все контейнеры остановлены (данные в Docker volumes и .local/ сохранены)."
    }
    else {
        Write-Err "docker compose down завершился с кодом $rc."
    }
}

function Show-ServerLogs {
    if (-not (Test-Path -LiteralPath $DevEnvPath -PathType Leaf)) {
        Write-Warn "Сначала запустите сервер."
        return
    }
    Write-Host ""
    Write-Host "Сервисы: [Enter = все] | server | nginx | tokenizer | redis | kafka | ranker | projections | event-publisher" -ForegroundColor Cyan
    $svc = (Read-Host "Выберите сервис").Trim()
    Write-Host "Показ логов (нажмите Ctrl+C для возврата в меню)..." -ForegroundColor Yellow
    $logArgs = @("logs", "-f", "--tail=100")
    if ($svc) { $logArgs += $svc }
    try {
        $null = Invoke-LanCompose $logArgs
    }
    catch {}
}

function Open-DashboardInBrowser {
    $primaryIp = Get-PrimaryLanIP
    $url = "https://${primaryIp}:8443"
    Write-Host "Открываю дашборд в браузере: $url" -ForegroundColor Green
    Start-Process $url
}

# --- Main ---
try {
    Test-Prerequisites
}
catch {
    Write-Err $_.Exception.Message
    exit 1
}

Show-StatusAndEndpoints

while ($true) {
    Write-Host ""
    Write-Host "----------------------- МЕНЮ СЕРВЕРА (PC #1) -----------------------" -ForegroundColor Cyan
    Write-Host "  [1] Запустить / Перезапустить сервер (обновить LAN-сертификат + up)"
    Write-Host "  [2] Показать статус сервисов, LAN IP и путь к ca.crt"
    Write-Host "  [3] Открыть дашборд Cordova в браузере"
    Write-Host "  [4] Показать логи сервисов"
    Write-Host "  [5] Остановить сервер (сохраняет данные)"
    Write-Host "  [0] Выход"
    Write-Host "--------------------------------------------------------------------" -ForegroundColor Cyan

    $choice = (Read-Host "Выберите действие [1-5, 0]").Trim()
    switch ($choice) {
        "1" {
            try { Start-CordovaServer }
            catch { Write-Err $_.Exception.Message }
        }
        "2" { Show-StatusAndEndpoints }
        "3" { Open-DashboardInBrowser }
        "4" { Show-ServerLogs }
        "5" { Stop-CordovaServer }
        "0" { break }
        default { Write-Warn "Неизвестный пункт: $choice" }
    }
    if ($choice -eq "0") { break }
}
