[CmdletBinding()]
param(
    [int]$Port = 4173,
    [string]$ServerUrl = "",
    [switch]$NoBrowser,
    [switch]$DevInsecureTls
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
    $cand = (Resolve-Path (Join-Path $ScriptDir "..\..")).Path
    if (Test-Path -LiteralPath (Join-Path $cand "infra\compose.yaml") -PathType Leaf) {
        $RepoRoot = $cand
    }
}
catch {}

function Find-CaCert {
    $cands = New-Object System.Collections.Generic.List[string]
    if ($env:CORDOVA_CA_CERT) { $cands.Add($env:CORDOVA_CA_CERT) }
    $cands.Add((Join-Path $ScriptDir "ca.crt"))
    if ($env:APPDATA) { $cands.Add((Join-Path $env:APPDATA "cordova\ca.crt")) }
    if ($RepoRoot) { $cands.Add((Join-Path $RepoRoot ".local\certs\ca.crt")) }
    foreach ($p in $cands) {
        if ($p -and (Test-Path -LiteralPath $p -PathType Leaf)) { return $p }
    }
    return ""
}

function Find-FreePort {
    param([int]$Preferred)
    for ($p = $Preferred; $p -lt ($Preferred + 20); $p++) {
        $listener = $null
        try {
            $listener = New-Object System.Net.Sockets.TcpListener([System.Net.IPAddress]::Loopback, $p)
            $listener.Start()
            $listener.Stop()
            return $p
        }
        catch {
            if ($listener) { try { $listener.Stop() } catch {} }
        }
    }
    return $Preferred
}

function Start-BrowserDelayed {
    param([string]$Url)
    if ($NoBrowser) { return }
    Start-Job -ScriptBlock {
        param($targetUrl)
        Start-Sleep -Milliseconds 900
        Start-Process $targetUrl
    } -ArgumentList $Url | Out-Null
}

function Ensure-TlsCallbackHelper {
    if ("CordovaProxyTlsHelper" -as [type]) { return }
    Add-Type -ReferencedAssemblies @("System.Net.Http", "System") -TypeDefinition @"
using System;
using System.Net.Http;
using System.Net.Security;
using System.Security.Cryptography.X509Certificates;

public static class CordovaProxyTlsHelper {
    public static Func<HttpRequestMessage, X509Certificate2, X509Chain, SslPolicyErrors, bool> AllowAll() {
        return delegate(HttpRequestMessage msg, X509Certificate2 cert, X509Chain chain, SslPolicyErrors errs) {
            return true;
        };
    }

    public static Func<HttpRequestMessage, X509Certificate2, X509Chain, SslPolicyErrors, bool> PinCa(X509Certificate2 caCert) {
        string expectedThumb = caCert.Thumbprint;
        byte[] caRaw = caCert.RawData;
        return delegate(HttpRequestMessage msg, X509Certificate2 cert, X509Chain chain, SslPolicyErrors errs) {
            if (cert == null) return false;
            if ((errs & SslPolicyErrors.RemoteCertificateNameMismatch) != 0) return false;
            using (var customChain = new X509Chain())
            using (var pinnedCa = new X509Certificate2(caRaw)) {
                customChain.ChainPolicy.RevocationMode = X509RevocationMode.NoCheck;
                customChain.ChainPolicy.VerificationFlags = X509VerificationFlags.AllowUnknownCertificateAuthority;
                customChain.ChainPolicy.ExtraStore.Add(pinnedCa);
                if (!customChain.Build(cert)) return false;
                var root = customChain.ChainElements[customChain.ChainElements.Count - 1].Certificate;
                return string.Equals(root.Thumbprint, expectedThumb, StringComparison.OrdinalIgnoreCase);
            }
        };
    }
}
"@
}

function Start-PowerShellFallbackProxy {
    param(
        [int]$ListenPort,
        [string]$CaPath,
        [string]$DefaultServer,
        [bool]$AllowInsecureTlsFlag = $false
    )

    Add-Type -AssemblyName System.Net.Http
    Ensure-TlsCallbackHelper
    $prefix = "http://127.0.0.1:${ListenPort}/"
    $listener = New-Object System.Net.HttpListener
    $listener.Prefixes.Add($prefix)
    $listener.Start()

    $rngBytes = New-Object byte[] 32
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try { $rng.GetBytes($rngBytes) } finally { $rng.Dispose() }
    $sessionToken = ([System.BitConverter]::ToString($rngBytes)).Replace("-", "").ToLowerInvariant()
    $sessionTokenBytes = [System.Text.Encoding]::UTF8.GetBytes($sessionToken)

    $allowedHosts = @("127.0.0.1:${ListenPort}", "localhost:${ListenPort}")
    $allowedOrigins = @("http://127.0.0.1:${ListenPort}", "http://localhost:${ListenPort}")
    $allowedEndpoints = @("GET /healthz", "GET /v1/models", "POST /v1/chat/completions")

    $caCertObj = $null
    if ($CaPath -and (Test-Path -LiteralPath $CaPath -PathType Leaf)) {
        $caCertObj = New-Object System.Security.Cryptography.X509Certificates.X509Certificate2($CaPath)
    }

    $mimeMap = @{
        ".html" = "text/html; charset=utf-8"
        ".js"   = "application/javascript; charset=utf-8"
        ".css"  = "text/css; charset=utf-8"
        ".json" = "application/json; charset=utf-8"
        ".svg"  = "image/svg+xml"
    }

    $maxBodyBytes = 1048576
    $cspValue = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self' https: http://127.0.0.1:* http://localhost:*; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

    function Add-SecurityHeaders {
        param($Response)
        $Response.Headers["Content-Security-Policy"] = $cspValue
        $Response.Headers["X-Content-Type-Options"] = "nosniff"
        $Response.Headers["X-Frame-Options"] = "DENY"
        $Response.Headers["Referrer-Policy"] = "no-referrer"
    }

    function Send-JsonError {
        param($Response, [int]$StatusCode, [string]$Code, [string]$Message)
        $json = (@{ error = @{ code = $Code; message = $Message } } | ConvertTo-Json -Compress)
        $bytes = [System.Text.Encoding]::UTF8.GetBytes($json)
        $Response.StatusCode = $StatusCode
        $Response.ContentType = "application/json; charset=utf-8"
        $Response.Headers.Add("Cache-Control", "no-store")
        Add-SecurityHeaders -Response $Response
        $Response.OutputStream.Write($bytes, 0, $bytes.Length)
        $Response.Close()
    }

    function Test-LocalRequest {
        param($Request, $Response, [bool]$RequireToken)
        $hostHdr = if ($Request.Headers["Host"]) { $Request.Headers["Host"].Trim().ToLowerInvariant() } else { "" }
        if ($allowedHosts -notcontains $hostHdr) {
            Send-JsonError -Response $Response -StatusCode 403 -Code "forbidden" -Message "Invalid Host header"
            return $false
        }
        $sfs = if ($Request.Headers["Sec-Fetch-Site"]) { $Request.Headers["Sec-Fetch-Site"].Trim().ToLowerInvariant() } else { "" }
        if ($sfs -eq "cross-site") {
            Send-JsonError -Response $Response -StatusCode 403 -Code "forbidden" -Message "Cross-site requests are forbidden"
            return $false
        }
        $originHdr = if ($Request.Headers["Origin"]) { $Request.Headers["Origin"].Trim().ToLowerInvariant() } else { "" }
        if ($originHdr -and ($allowedOrigins -notcontains $originHdr)) {
            Send-JsonError -Response $Response -StatusCode 403 -Code "forbidden" -Message "Invalid Origin header"
            return $false
        }
        if ($RequireToken) {
            $provided = if ($Request.Headers["X-Cordova-Proxy-Token"]) { $Request.Headers["X-Cordova-Proxy-Token"].Trim() } else { "" }
            $providedBytes = [System.Text.Encoding]::UTF8.GetBytes($provided)
            $diff = $providedBytes.Length -bxor $sessionTokenBytes.Length
            $cmpLen = [Math]::Min($providedBytes.Length, $sessionTokenBytes.Length)
            for ($i = 0; $i -lt $cmpLen; $i++) {
                $diff = $diff -bor ($providedBytes[$i] -bxor $sessionTokenBytes[$i])
            }
            if ($diff -ne 0 -or $providedBytes.Length -ne $sessionTokenBytes.Length) {
                Send-JsonError -Response $Response -StatusCode 403 -Code "forbidden" -Message "Missing or invalid X-Cordova-Proxy-Token"
                return $false
            }
        }
        return $true
    }

    Write-Host "[OK] Локальный прокси (PowerShell .NET fallback) запущен: $prefix" -ForegroundColor Green
    Write-Host "     Нажмите Ctrl+C для остановки." -ForegroundColor DarkGray

    $runspacePool = [runspacefactory]::CreateRunspacePool(1, 8)
    $runspacePool.Open()
    $activeJobs = New-Object System.Collections.Generic.List[object]

    $requestHandler = {
        param(
            $ctx,
            [string]$ScriptDir,
            [string]$CaPath,
            [byte[]]$CaRaw,
            [string]$CaThumbprint,
            [string]$DefaultServer,
            [bool]$AllowInsecureTlsFlag,
            [string]$sessionToken,
            [byte[]]$sessionTokenBytes,
            [string[]]$allowedHosts,
            [string[]]$allowedOrigins,
            [string[]]$allowedEndpoints,
            [hashtable]$mimeMap,
            [int]$maxBodyBytes,
            [string]$cspValue
        )
        $req = $ctx.Request
        $res = $ctx.Response

        function Add-SecHdr($Response) {
            $Response.Headers["Content-Security-Policy"] = $cspValue
            $Response.Headers["X-Content-Type-Options"] = "nosniff"
            $Response.Headers["X-Frame-Options"] = "DENY"
            $Response.Headers["Referrer-Policy"] = "no-referrer"
        }

        function Send-Err($Response, [int]$StatusCode, [string]$Code, [string]$Message) {
            $json = (@{ error = @{ code = $Code; message = $Message } } | ConvertTo-Json -Compress)
            $bytes = [System.Text.Encoding]::UTF8.GetBytes($json)
            $Response.StatusCode = $StatusCode
            $Response.ContentType = "application/json; charset=utf-8"
            $Response.Headers["Cache-Control"] = "no-store"
            Add-SecHdr $Response
            $Response.OutputStream.Write($bytes, 0, $bytes.Length)
            $Response.Close()
        }

        function Check-Local($Request, $Response, [bool]$RequireToken) {
            $hostHdr = if ($Request.Headers["Host"]) { $Request.Headers["Host"].Trim().ToLowerInvariant() } else { "" }
            if ($allowedHosts -notcontains $hostHdr) {
                Send-Err $Response 403 "forbidden" "Invalid Host header"
                return $false
            }
            $sfs = if ($Request.Headers["Sec-Fetch-Site"]) { $Request.Headers["Sec-Fetch-Site"].Trim().ToLowerInvariant() } else { "" }
            if ($sfs -eq "cross-site") {
                Send-Err $Response 403 "forbidden" "Cross-site requests are forbidden"
                return $false
            }
            $originHdr = if ($Request.Headers["Origin"]) { $Request.Headers["Origin"].Trim().ToLowerInvariant() } else { "" }
            if ($originHdr -and ($allowedOrigins -notcontains $originHdr)) {
                Send-Err $Response 403 "forbidden" "Invalid Origin header"
                return $false
            }
            if ($RequireToken) {
                $provided = if ($Request.Headers["X-Cordova-Proxy-Token"]) { $Request.Headers["X-Cordova-Proxy-Token"].Trim() } else { "" }
                $providedBytes = [System.Text.Encoding]::UTF8.GetBytes($provided)
                $diff = $providedBytes.Length -bxor $sessionTokenBytes.Length
                $cmpLen = [Math]::Min($providedBytes.Length, $sessionTokenBytes.Length)
                for ($i = 0; $i -lt $cmpLen; $i++) {
                    $diff = $diff -bor ($providedBytes[$i] -bxor $sessionTokenBytes[$i])
                }
                if ($diff -ne 0 -or $providedBytes.Length -ne $sessionTokenBytes.Length) {
                    Send-Err $Response 403 "forbidden" "Missing or invalid X-Cordova-Proxy-Token"
                    return $false
                }
            }
            return $true
        }

        try {
            $path = $req.Url.AbsolutePath

            if ($path -eq "/proxy/info") {
                if (-not (Check-Local $req $res $true)) { return }
                $infoObj = @{
                    proxyMode           = $true
                    runtime             = "powershell"
                    hasCaCert           = [bool]($null -ne $CaRaw)
                    caCertPath          = if ($CaPath) { $CaPath } else { $null }
                    allowInsecureLanTls = [bool]($AllowInsecureTlsFlag -and ($null -eq $CaRaw))
                    defaultServerUrl    = $DefaultServer
                }
                $bytes = [System.Text.Encoding]::UTF8.GetBytes(($infoObj | ConvertTo-Json -Compress))
                $res.StatusCode = 200
                $res.ContentType = "application/json; charset=utf-8"
                $res.Headers["Cache-Control"] = "no-store"
                Add-SecHdr $res
                $res.OutputStream.Write($bytes, 0, $bytes.Length)
                $res.Close()
                return
            }

            if ($path.StartsWith("/proxy/")) {
                if (-not (Check-Local $req $res $true)) { return }
                $upstreamPath = $path.Substring(6)
                $endpointKey = "$($req.HttpMethod) $upstreamPath"
                if ($allowedEndpoints -notcontains $endpointKey) {
                    Send-Err $res 403 "forbidden" "$endpointKey not allowed by local demo proxy"
                    return
                }

                $targetBase = $req.Headers["X-Cordova-Target"]
                if (-not $targetBase) { $targetBase = $DefaultServer }
                $targetBase = if ($targetBase) { $targetBase.Trim() } else { "" }
                $targetUri = $null
                $validTarget = (
                    $targetBase -and
                    (-not $targetBase.Contains("?")) -and
                    (-not $targetBase.Contains("#")) -and
                    [System.Uri]::TryCreate($targetBase, [System.UriKind]::Absolute, [ref]$targetUri) -and
                    ($targetUri.Scheme -eq "http" -or $targetUri.Scheme -eq "https") -and
                    (-not $targetUri.UserInfo) -and
                    (-not $targetUri.Query) -and
                    (-not $targetUri.Fragment) -and
                    ($targetUri.AbsolutePath -eq "" -or $targetUri.AbsolutePath -eq "/")
                )
                if (-not $validTarget) {
                    Send-Err $res 400 "invalid_request" "invalid X-Cordova-Target URL (only scheme://host[:port] allowed)"
                    return
                }

                if ($targetUri.Scheme -eq "http" -and $req.Headers["Authorization"] -and (-not $AllowInsecureTlsFlag)) {
                    Send-Err $res 403 "insecure_transport_blocked" "Authorization over plain http:// is blocked unless -DevInsecureTls is passed"
                    return
                }

                $handler = New-Object System.Net.Http.HttpClientHandler
                $handler.AllowAutoRedirect = $false
                $caObj = $null
                if ($null -ne $CaRaw) {
                    $caObj = New-Object System.Security.Cryptography.X509Certificates.X509Certificate2(,$CaRaw)
                    $handler.ServerCertificateCustomValidationCallback = [CordovaProxyTlsHelper]::PinCa($caObj)
                }
                elseif ($AllowInsecureTlsFlag) {
                    $handler.ServerCertificateCustomValidationCallback = [CordovaProxyTlsHelper]::AllowAll()
                }

                $httpClient = New-Object System.Net.Http.HttpClient($handler)
                $httpClient.Timeout = [TimeSpan]::FromSeconds(160)
                $upReq = $null
                $upRes = $null
                $headersSent = $false
                try {
                    $upUri = New-Object System.Uri($targetUri, $upstreamPath)
                    $upReq = New-Object System.Net.Http.HttpRequestMessage((New-Object System.Net.Http.HttpMethod($req.HttpMethod)), $upUri)
                    if ($req.Headers["Authorization"]) {
                        [void]$upReq.Headers.TryAddWithoutValidation("Authorization", $req.Headers["Authorization"])
                    }
                    if ($req.Headers["Idempotency-Key"]) {
                        [void]$upReq.Headers.TryAddWithoutValidation("Idempotency-Key", $req.Headers["Idempotency-Key"])
                    }
                    if ($req.HasEntityBody) {
                        if ($req.ContentLength64 -gt $maxBodyBytes) {
                            Send-Err $res 413 "payload_too_large" "Request body exceeds 1 MiB limit"
                            return
                        }
                        $ms = New-Object System.IO.MemoryStream
                        try {
                            $readBuf = New-Object byte[] 8192
                            $totalRead = 0
                            while ($true) {
                                $n = $req.InputStream.Read($readBuf, 0, $readBuf.Length)
                                if ($n -le 0) { break }
                                $totalRead += $n
                                if ($totalRead -gt $maxBodyBytes) {
                                    Send-Err $res 413 "payload_too_large" "Request body exceeds 1 MiB limit"
                                    return
                                }
                                $ms.Write($readBuf, 0, $n)
                            }
                            $content = New-Object System.Net.Http.ByteArrayContent($ms.ToArray())
                        }
                        finally {
                            $ms.Dispose()
                        }
                        $ct = if ($req.ContentType) { $req.ContentType } else { "application/json" }
                        $content.Headers.ContentType = [System.Net.Http.Headers.MediaTypeHeaderValue]::Parse($ct)
                        $upReq.Content = $content
                    }

                    $upRes = $httpClient.SendAsync($upReq, [System.Net.Http.HttpCompletionOption]::ResponseHeadersRead).GetAwaiter().GetResult()
                    $headersSent = $true
                    $statusInt = [int]$upRes.StatusCode
                    $res.StatusCode = $statusInt
                    if ($upRes.Content.Headers.ContentType) {
                        $res.ContentType = $upRes.Content.Headers.ContentType.ToString()
                    }
                    $reqIdVals = $null
                    if ($upRes.Headers.TryGetValues("X-Request-ID", [ref]$reqIdVals)) {
                        $res.Headers["X-Request-ID"] = ($reqIdVals -join ",")
                    }
                    $res.Headers["Cache-Control"] = "no-store"
                    Add-SecHdr $res

                    $bodiless = ($statusInt -ge 100 -and $statusInt -lt 200) -or ($statusInt -eq 204) -or ($statusInt -eq 304) -or ($req.HttpMethod -eq "HEAD")
                    if (-not $bodiless) {
                        $res.SendChunked = $true
                        $upStream = $upRes.Content.ReadAsStreamAsync().GetAwaiter().GetResult()
                        try {
                            $buf = New-Object byte[] 2048
                            while ($true) {
                                $read = $upStream.Read($buf, 0, $buf.Length)
                                if ($read -le 0) { break }
                                $res.OutputStream.Write($buf, 0, $read)
                                $res.OutputStream.Flush()
                            }
                        }
                        finally {
                            $upStream.Dispose()
                        }
                    }
                    $res.Close()
                }
                catch {
                    if (-not $headersSent) {
                        $exMsg = if ($_.Exception.InnerException) { $_.Exception.InnerException.Message } else { $_.Exception.Message }
                        $errCode = "proxy_upstream_error"
                        if ($exMsg -match "SSL|TLS|certificate|Authentication|RemoteCertificate") {
                            $errCode = "tls_verification_failed"
                        }
                        Send-Err $res 502 $errCode $exMsg
                    }
                    else {
                        try { $res.Abort() } catch {}
                    }
                }
                finally {
                    if ($upRes) { $upRes.Dispose() }
                    if ($upReq) { $upReq.Dispose() }
                    $httpClient.Dispose()
                    $handler.Dispose()
                    if ($caObj) { $caObj.Dispose() }
                }
                return
            }

            if (-not (Check-Local $req $res $false)) { return }
            if ($req.HttpMethod -ne "GET" -and $req.HttpMethod -ne "HEAD") {
                $res.StatusCode = 405
                Add-SecHdr $res
                $res.Close()
                return
            }
            $rel = if ($path -eq "/" -or $path -eq "") { "index.html" } else { $path.TrimStart('/') }
            $allowedStatic = @("index.html", "app.js", "styles.css")
            if ($allowedStatic -notcontains $rel) {
                $res.StatusCode = 404
                Add-SecHdr $res
                $res.Close()
                return
            }
            $full = Join-Path $ScriptDir $rel
            if (-not (Test-Path -LiteralPath $full -PathType Leaf)) {
                $res.StatusCode = 404
                Add-SecHdr $res
                $res.Close()
                return
            }
            $ext = [System.IO.Path]::GetExtension($full).ToLowerInvariant()
            $res.ContentType = if ($mimeMap.ContainsKey($ext)) { $mimeMap[$ext] } else { "application/octet-stream" }
            $res.Headers["Cache-Control"] = "no-store"
            Add-SecHdr $res
            if ($rel -eq "index.html") {
                $html = [System.IO.File]::ReadAllText($full, [System.Text.Encoding]::UTF8)
                $metaTag = "  <meta name=`"cordova-proxy-token`" content=`"$sessionToken`">`n</head>"
                if ($html.Contains("</head>")) {
                    $html = $html.Replace("</head>", $metaTag)
                }
                $fileBytes = [System.Text.Encoding]::UTF8.GetBytes($html)
            }
            else {
                $fileBytes = [System.IO.File]::ReadAllBytes($full)
            }
            $res.StatusCode = 200
            $res.ContentLength64 = $fileBytes.Length
            if ($req.HttpMethod -ne "HEAD") {
                $res.OutputStream.Write($fileBytes, 0, $fileBytes.Length)
            }
            $res.Close()
        }
        catch {
            try { $res.Abort() } catch {}
        }
    }

    $caRawBytes = if ($null -ne $caCertObj) { $caCertObj.RawData } else { $null }
    $caThumb = if ($null -ne $caCertObj) { $caCertObj.Thumbprint } else { "" }

    try {
        while ($listener.IsListening) {
            # Reap completed worker runspaces
            for ($j = $activeJobs.Count - 1; $j -ge 0; $j--) {
                $item = $activeJobs[$j]
                if ($item.Handle.IsCompleted) {
                    try { $item.PowerShell.EndInvoke($item.Handle) | Out-Null } catch {}
                    $item.PowerShell.Dispose()
                    $activeJobs.RemoveAt($j)
                }
            }
            $ctx = $listener.GetContext()
            $ps = [powershell]::Create()
            $ps.RunspacePool = $runspacePool
            [void]$ps.AddScript($requestHandler).AddArgument($ctx).AddArgument($ScriptDir).AddArgument($CaPath).AddArgument($caRawBytes).AddArgument($caThumb).AddArgument($DefaultServer).AddArgument([bool]$AllowInsecureTlsFlag).AddArgument($sessionToken).AddArgument($sessionTokenBytes).AddArgument($allowedHosts).AddArgument($allowedOrigins).AddArgument($allowedEndpoints).AddArgument($mimeMap).AddArgument($maxBodyBytes).AddArgument($cspValue)
            $handle = $ps.BeginInvoke()
            $activeJobs.Add([pscustomobject]@{ PowerShell = $ps; Handle = $handle })
        }
    }
    finally {
        foreach ($item in $activeJobs) {
            try { $item.PowerShell.Stop() } catch {}
            try { $item.PowerShell.Dispose() } catch {}
        }
        $runspacePool.Close()
        $runspacePool.Dispose()
        $listener.Stop()
        $listener.Close()
        if ($caCertObj) { $caCertObj.Dispose() }
    }
}

# --- Main ---
Write-Host ""
Write-Host "==================================================================" -ForegroundColor Cyan
Write-Host "  CORDOVA CLIENT APP (PC #3)" -ForegroundColor Cyan
Write-Host "==================================================================" -ForegroundColor Cyan

$caCert = Find-CaCert
$actualPort = Find-FreePort -Preferred $Port
$appUrl = "http://127.0.0.1:${actualPort}/"

if ($caCert) {
    Write-Host "[OK]  Найден CA-сертификат: $caCert" -ForegroundColor Green
}
elseif ($DevInsecureTls) {
    Write-Host "[!]   ВНИМАНИЕ: включён -DevInsecureTls (проверка TLS отключена, разрешена отправка Auth по HTTP)." -ForegroundColor Yellow
}
else {
    Write-Host "[!]   Файл ca.crt не найден рядом с приложением ($ScriptDir\ca.crt)." -ForegroundColor Yellow
    Write-Host "      Проверка TLS включена (fail-closed). Скопируйте ca.crt с ПК #1 или передайте -DevInsecureTls для локальной отладки." -ForegroundColor DarkGray
}

Write-Host "[OK]  Локальный адрес приложения: $appUrl" -ForegroundColor Green
Write-Host "      Локальный прокси устраняет блокировку CORS и self-signed TLS в браузере." -ForegroundColor DarkGray
Write-Host ""

Start-BrowserDelayed -Url $appUrl

$proxyArgs = @()
if ($DevInsecureTls) { $proxyArgs += "--dev-insecure-tls" }

$nodeCmd = Get-Command node -ErrorAction SilentlyContinue
if ($nodeCmd) {
    $env:CORDOVA_CLIENT_PORT = "$actualPort"
    if ($caCert) { $env:CORDOVA_CA_CERT = $caCert }
    if ($ServerUrl) { $env:CORDOVA_DEFAULT_SERVER = $ServerUrl }
    & $nodeCmd.Source (Join-Path $ScriptDir "proxy-server.js") @proxyArgs
    exit $LASTEXITCODE
}

$pyCmd = Get-Command python -ErrorAction SilentlyContinue
if (-not $pyCmd) { $pyCmd = Get-Command python3 -ErrorAction SilentlyContinue }
if ($pyCmd) {
    $env:CORDOVA_CLIENT_PORT = "$actualPort"
    if ($caCert) { $env:CORDOVA_CA_CERT = $caCert }
    if ($ServerUrl) { $env:CORDOVA_DEFAULT_SERVER = $ServerUrl }
    & $pyCmd.Source (Join-Path $ScriptDir "proxy_server.py") @proxyArgs
    exit $LASTEXITCODE
}

Start-PowerShellFallbackProxy -ListenPort $actualPort -CaPath $caCert -DefaultServer $ServerUrl -AllowInsecureTlsFlag ([bool]$DevInsecureTls)
