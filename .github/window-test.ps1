# Opens dantecheck like a double-click does, and uses its window like a person does.
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes, System.Windows.Forms, System.Drawing
Add-Type -Namespace Win32 -Name User -MemberDefinition @'
[DllImport("user32.dll")] public static extern bool PostMessage(IntPtr window, uint message, IntPtr w, IntPtr l);
[DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr window, int state);
'@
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

# Returns the control with this text, in the window or in a question, if it can be used.
function Get-Control([string]$name) {
    foreach ($window in $ui::RootElement.FindAll('Children', (Get-Condition $ui::ProcessIdProperty $app.Id))) {
        $control = $window.FindFirst('Descendants', (Get-Condition $ui::NameProperty $name))
        if ($control -and $control.Current.IsEnabled) { return $control }
    }
}

function Wait-Control([string]$name) { Wait-For "control '$name'" { Get-Control $name } }

function Click([string]$name) {
    $button = [IntPtr](Wait-Control $name).Current.NativeWindowHandle
    [void][Win32.User]::PostMessage($button, 0x00F5, 0, 0) # BM_CLICK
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
    Wait-Control 'Off air: start, and run all phases' | Out-Null
    Save-Screen 'question'
    Click 'Cancel'
    Start-Sleep 1 # shorter than a check
    $run = Get-Control 'Run check'
    if (-not $run) { throw 'Cancel started the stress test' }

    # Back from maximized, the button must be in its old place in the window. The label never moves there.
    $label = Wait-Control 'Network adapter'
    $offset = { $run.Current.BoundingRectangle.Left - $label.Current.BoundingRectangle.Left }
    $before = & $offset
    [void][Win32.User]::ShowWindow($app.MainWindowHandle, 3) # SW_MAXIMIZE
    Wait-For 'move of the button' { (& $offset) -ne $before } | Out-Null
    Start-Sleep 1 # Windows animates this
    Save-Screen 'maximized'
    [void][Win32.User]::ShowWindow($app.MainWindowHandle, 9) # SW_RESTORE
    Wait-For 'button in its old place' { (& $offset) -eq $before } | Out-Null
    Start-Sleep 1
    Save-Screen 'restored'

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
