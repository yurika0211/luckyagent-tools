# Resident UI Automation helper for the Windows computer backend (#621).
#
# Protocol: one JSON request per stdin line, one JSON response per stdout line,
# shaped {"result": <any>} on success or {"error": "<message>"} on failure. This
# mirrors the Linux AT-SPI helper so the Go side speaks one NDJSON dialect.
#
# Ops:
#   {"op":"observe","window":""}  -> {window, nodes:[...], truncated}
#   {"op":"act","element_id","kind","element_action","text"} -> {ok:true}
#
# Nodes use native UIA vocabulary (LocalizedControlType, pattern-derived action
# names); the Go normalizer maps them onto the cross-platform contract.

$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes
Add-Type @"
using System;
using System.Runtime.InteropServices;
public static class NativeFg {
    [DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();
}
"@

# Element handles indexed by RuntimeId string, rebuilt on each observe so an act
# call can resolve the id the model was shown.
$script:nodes = @{}

function Get-RuntimeId($element) {
    try { return [string]::Join('.', $element.GetRuntimeId()) } catch { return $null }
}

function Get-Actions($element) {
    $actions = @()
    try { if ($element.GetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern)) { $actions += 'invoke' } } catch {}
    try {
        $vp = $element.GetCurrentPattern([System.Windows.Automation.ValuePattern]::Pattern)
        if ($vp -and -not $vp.Current.IsReadOnly) { $actions += 'set_text' }
    } catch {}
    try { if ($element.GetCurrentPattern([System.Windows.Automation.TogglePattern]::Pattern)) { $actions += 'toggle' } } catch {}
    try { if ($element.GetCurrentPattern([System.Windows.Automation.SelectionItemPattern]::Pattern)) { $actions += 'select' } } catch {}
    try { if ($element.GetCurrentPattern([System.Windows.Automation.ExpandCollapsePattern]::Pattern)) { $actions += 'expand' } } catch {}
    try { if ($element.GetCurrentPattern([System.Windows.Automation.ScrollItemPattern]::Pattern)) { $actions += 'scroll' } } catch {}
    return $actions
}

function Observe($window) {
    $hwnd = [NativeFg]::GetForegroundWindow()
    if ($hwnd -eq [IntPtr]::Zero) { throw 'no foreground window' }
    $root = [System.Windows.Automation.AutomationElement]::FromHandle($hwnd)
    if ($null -eq $root) { throw 'cannot attach to foreground window' }

    $script:nodes = @{}
    $walker = [System.Windows.Automation.TreeWalker]::ControlViewWalker
    $records = New-Object System.Collections.ArrayList
    $queue = New-Object System.Collections.Queue
    $queue.Enqueue(@{ el = $root; parent = ''; depth = 0 })
    $visits = 0
    $truncated = $false

    while ($queue.Count -gt 0) {
        if ($records.Count -ge 200 -or $visits -ge 1000) { $truncated = $true; break }
        $visits++
        $item = $queue.Dequeue()
        $el = $item.el
        try {
            $info = $el.Current
            if (-not $info.IsOffscreen) {
                $rid = Get-RuntimeId $el
                if ($rid) {
                    $r = $info.BoundingRectangle
                    $bounds = @{ x = [int]$r.X; y = [int]$r.Y; width = [int]$r.Width; height = [int]$r.Height }
                    $editable = $false
                    try {
                        $vp = $el.GetCurrentPattern([System.Windows.Automation.ValuePattern]::Pattern)
                        if ($vp -and -not $vp.Current.IsReadOnly) { $editable = $true }
                    } catch {}
                    [void]$records.Add(@{
                        id = $rid; parent_id = $item.parent; name = [string]$info.Name;
                        role = [string]$info.LocalizedControlType; bounds = $bounds;
                        actions = Get-Actions $el; editable = $editable;
                        focusable = [bool]$info.IsKeyboardFocusable; enabled = [bool]$info.IsEnabled
                    })
                    $script:nodes[$rid] = $el
                    if ($item.depth -lt 12) {
                        $child = $walker.GetFirstChild($el)
                        while ($null -ne $child -and $queue.Count -lt 1000) {
                            $queue.Enqueue(@{ el = $child; parent = $rid; depth = $item.depth + 1 })
                            $child = $walker.GetNextSibling($child)
                        }
                    }
                }
            }
        } catch { continue }
    }

    $win = ''
    try { $win = [string]$root.Current.Name } catch {}
    return @{ window = $win; nodes = $records.ToArray(); truncated = $truncated }
}

function Act($req) {
    $el = $script:nodes[[string]$req.element_id]
    if ($null -eq $el) { throw 'element_id is not in the latest accessibility observation' }
    switch ([string]$req.kind) {
        'focus' { $el.SetFocus(); return @{ ok = $true } }
        'set_text' {
            $vp = $el.GetCurrentPattern([System.Windows.Automation.ValuePattern]::Pattern)
            if ($null -eq $vp) { throw 'element does not support set_text' }
            $el.SetFocus()
            $vp.SetValue([string]$req.text)
            return @{ ok = $true }
        }
        'invoke' {
            $ea = [string]$req.element_action
            switch ($ea) {
                'toggle'  { $el.GetCurrentPattern([System.Windows.Automation.TogglePattern]::Pattern).Toggle(); return @{ ok = $true } }
                'select'  { $el.GetCurrentPattern([System.Windows.Automation.SelectionItemPattern]::Pattern).Select(); return @{ ok = $true } }
                'expand'  {
                    $ecp = $el.GetCurrentPattern([System.Windows.Automation.ExpandCollapsePattern]::Pattern)
                    if ($ecp.Current.ExpandCollapseState -eq [System.Windows.Automation.ExpandCollapseState]::Collapsed) { $ecp.Expand() } else { $ecp.Collapse() }
                    return @{ ok = $true }
                }
                'scroll_into_view' { $el.GetCurrentPattern([System.Windows.Automation.ScrollItemPattern]::Pattern).ScrollIntoView(); return @{ ok = $true } }
                default {
                    $ip = $el.GetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern)
                    if ($null -eq $ip) { throw 'element does not support invoke' }
                    $ip.Invoke()
                    return @{ ok = $true }
                }
            }
        }
        default { throw "unsupported accessibility action: $($req.kind)" }
    }
}

while ($true) {
    $line = [Console]::In.ReadLine()
    if ($null -eq $line) { break }
    if ($line.Trim().Length -eq 0) { continue }
    try {
        $req = $line | ConvertFrom-Json
        switch ([string]$req.op) {
            'observe' { $result = Observe ([string]$req.window) }
            'act'     { $result = Act $req }
            default   { throw "unknown op: $($req.op)" }
        }
        $resp = @{ result = $result }
    } catch {
        $resp = @{ error = [string]$_.Exception.Message }
    }
    # Depth covers window/nodes/bounds/actions nesting; compress to one line.
    [Console]::Out.WriteLine(($resp | ConvertTo-Json -Depth 8 -Compress))
    [Console]::Out.Flush()
}
