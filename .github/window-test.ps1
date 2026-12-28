# Opens dantecheck like a double-click does, and uses its window like a person does.
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes, System.Windows.Forms, System.Drawing
$ui = [System.Windows.Automation.AutomationElement]
$shots = New-Item -ItemType Directory -Force screenshots

function Wait-For([string]$what, [scriptblock]$check) {
    foreach ($i in 1..60) {
        if ($app.HasExited) { throw "dantecheck ended with code $($app.ExitCode)" }
        $found = & $check
        if ($found) { return $found }
        Start-Sleep -Milliseconds 500
    }
    throw "no $what"
}

function Get-Condition($property, $value) { [System.Windows.Automation.PropertyCondition]::new($property, $value) }

# Returns the control with this text, in the window or in a question, as soon as it can be used.
function Wait-Control([string]$name) {
    Wait-For "control '$name'" {
        foreach ($window in $ui::RootElement.FindAll('Children', (Get-Condition $ui::ProcessIdProperty $app.Id))) {
            $control = $window.FindFirst('Descendants', (Get-Condition $ui::NameProperty $name))
            if ($control -and $control.Current.IsEnabled) { return $control }
        }
    }
}

function Click([string]$name) {
    (Wait-Control $name).GetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern).Invoke()
}

function Save-Screen([string]$name) {
    $area = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
    $picture = [System.Drawing.Bitmap]::new($area.Width, $area.Height)
    [System.Drawing.Graphics]::FromImage($picture).CopyFromScreen($area.Location, [System.Drawing.Point]::Empty, $area.Size)
    $picture.Save("$shots\$name.png")
}

$adapter = (Get-NetIPAddress -AddressFamily IPv4 | Where-Object { $_.InterfaceAlias -notlike 'Loopback*' } | Select-Object -First 1).InterfaceAlias
$app = Start-Process .\zwfm-dantecheck.exe -ArgumentList '--adapter', "`"$adapter`"", '--duration', '3s' -PassThru
try {
    Wait-For 'window' { $app.Refresh(); $app.MainWindowTitle -like 'dantecheck - *' } | Out-Null
    Wait-Control 'Stop' | Out-Null
    Wait-Control 'Run check' | Out-Null # the check is over
    Wait-Control 'OK' | Out-Null # a row in the list
    Save-Screen 'results'

    # A watch must leave a report.
    Click 'Watch...'
    Click 'Start watch'
    $report = Wait-For 'report' { Get-Content "$env:ProgramData\dantecheck\watch-*.txt" -ErrorAction SilentlyContinue | Out-String }
    if ($report -notmatch 'Events:') { throw "no report of the watch: $report" }
    Write-Output $report
    Save-Screen 'watch'
    Click 'Stop'
    Wait-Control 'Run check' | Out-Null

    # The stress test must not start without an answer.
    Click 'Stress test...'
    Wait-Control 'Is this PC off air and not recording?' | Out-Null
    Save-Screen 'question'
    Click 'Cancel'
    Wait-Control 'Run check' | Out-Null

    [void]$app.CloseMainWindow()
    if (-not $app.WaitForExit(10000)) { throw 'dantecheck keeps running after its window closes' }
    if ($app.ExitCode -ne 0) { throw "dantecheck ended with code $($app.ExitCode)" }
}
catch {
    Save-Screen 'error'
    throw
}
finally {
    if (-not $app.HasExited) { $app.Kill() }
}

$text = .\zwfm-dantecheck.exe --text --adapter $adapter --duration 2s | Out-String
if ($text -notmatch 'Result: ') { throw "no results as text: $text" }
Write-Output $text
