# Opens dantecheck like a double-click does, and checks that its window works.
$ErrorActionPreference = 'Stop'

function Wait-For([string]$what, [scriptblock]$check) {
    foreach ($i in 1..60) {
        if ($app.HasExited) { throw "dantecheck ended with code $($app.ExitCode)" }
        $found = & $check
        if ($found) { return $found }
        Start-Sleep -Milliseconds 500
    }
    throw "no $what"
}

$adapter = (Get-NetIPAddress -AddressFamily IPv4 | Where-Object { $_.InterfaceAlias -notlike 'Loopback*' } | Select-Object -First 1).InterfaceAlias
$app = Start-Process .\zwfm-dantecheck.exe -ArgumentList '--adapter', "`"$adapter`"", '--duration', '3s' -PassThru
try {
    Wait-For 'window' { $app.Refresh(); $app.MainWindowTitle -eq 'dantecheck' } | Out-Null
    Wait-For 'page in the window' { Get-CimInstance Win32_Process -Filter "Name='msedgewebview2.exe'" | Where-Object ParentProcessId -EQ $app.Id } | Out-Null

    $port = (Get-NetTCPConnection -OwningProcess $app.Id -State Listen | Where-Object LocalAddress -EQ '127.0.0.1').LocalPort
    $url = "http://127.0.0.1:$port"
    Wait-For 'result' { (Invoke-WebRequest $url).Content -notmatch 'data-busy' } | Out-Null

    # A watch must leave a report.
    Invoke-WebRequest "$url/start" -Method Post -Body @{ adapter = $adapter; watch = 'yes' } | Out-Null
    $report = Wait-For 'report' { Get-Content "$env:ProgramData\dantecheck\watch-*.txt" -ErrorAction SilentlyContinue | Out-String }
    if ($report -notmatch 'Events:') { throw "no report of the watch: $report" }
    Write-Output $report

    [void]$app.CloseMainWindow()
    if (-not $app.WaitForExit(10000)) { throw 'dantecheck keeps running after its window closes' }
    if ($app.ExitCode -ne 0) { throw "dantecheck ended with code $($app.ExitCode)" }
}
finally {
    if (-not $app.HasExited) { $app.Kill() }
}

$text = .\zwfm-dantecheck.exe --text --adapter $adapter --duration 2s | Out-String
if ($text -notmatch 'Result: ') { throw "no results as text: $text" }
Write-Output $text
