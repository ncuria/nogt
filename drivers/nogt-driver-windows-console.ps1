# nogt-driver-windows-console: the Windows driver (docs/design.md sec. 3.2). Windows PowerShell 5.1, which
# ships with Windows; the console work is C# compiled in memory by Add-Type. Nothing to install.
#
#   capabilities | list [--tail N] | read <id> <lines> | send <id> [--no-submit] (text on stdin)
#   keys <id> <key>... | host | keep-awake <pid> | serve
#
# <id> is the pid of a claude process. Reading and typing attach to that process's console
# (AttachConsole), read its screen buffer (ReadConsoleOutputCharacter), and inject key events
# into its input buffer (WriteConsoleInput). Written for classic console windows and for Windows
# Terminal tabs (ConPTY). No window focus is needed.
#
# STATUS: has undergone limited testing, with Claude Code in PowerShell.
# `nogt doctor` checks it on a new machine.

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2

Add-Type -TypeDefinition @'
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using System.Text;

public static class NogtCon {
    [DllImport("kernel32.dll", SetLastError = true)] static extern bool FreeConsole();
    [DllImport("kernel32.dll", SetLastError = true)] static extern bool AttachConsole(uint pid);
    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    static extern IntPtr CreateFileW(string name, uint access, uint share, IntPtr sec, uint disp, uint flags, IntPtr tmpl);
    [DllImport("kernel32.dll", SetLastError = true)] static extern bool CloseHandle(IntPtr h);
    [DllImport("kernel32.dll", SetLastError = true)] static extern bool GetConsoleScreenBufferInfo(IntPtr h, out CSBI info);
    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    static extern bool ReadConsoleOutputCharacterW(IntPtr h, [Out] char[] buf, uint len, COORD at, out uint read);
    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    static extern bool WriteConsoleInputW(IntPtr h, INPUT_RECORD[] recs, uint n, out uint written);
    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode)] static extern uint GetConsoleTitleW([Out] char[] buf, uint size);
    [DllImport("kernel32.dll")] public static extern uint SetThreadExecutionState(uint flags);
    [DllImport("kernel32.dll")] static extern bool SetConsoleCtrlHandler(IntPtr handler, bool add);
    [DllImport("ntdll.dll")] static extern int NtQueryInformationProcess(IntPtr h, int cls, ref PBI info, int len, out int ret);
    [DllImport("kernel32.dll", SetLastError = true)] static extern IntPtr OpenProcess(uint access, bool inherit, uint pid);
    [DllImport("kernel32.dll", SetLastError = true)] static extern bool IsWow64Process(IntPtr h, out bool wow64);
    [DllImport("kernel32.dll", SetLastError = true)]
    static extern bool ReadProcessMemory(IntPtr h, IntPtr addr, [Out] byte[] buf, IntPtr size, out IntPtr read);

    [StructLayout(LayoutKind.Sequential)] public struct COORD { public short X, Y; }
    [StructLayout(LayoutKind.Sequential)] public struct SMALL_RECT { public short Left, Top, Right, Bottom; }
    [StructLayout(LayoutKind.Sequential)] public struct CSBI { public COORD Size; public COORD Cursor; public ushort Attr; public SMALL_RECT Window; public COORD MaxSize; }
    [StructLayout(LayoutKind.Explicit, CharSet = CharSet.Unicode)] public struct KEY_EVENT_RECORD {
        [FieldOffset(0)] public int KeyDown; [FieldOffset(4)] public ushort Repeat; [FieldOffset(6)] public ushort VKey;
        [FieldOffset(8)] public ushort VScan; [FieldOffset(10)] public char UChar; [FieldOffset(12)] public uint Ctrl;
    }
    [StructLayout(LayoutKind.Explicit)] public struct INPUT_RECORD { [FieldOffset(0)] public ushort EventType; [FieldOffset(4)] public KEY_EVENT_RECORD Key; }
    [StructLayout(LayoutKind.Sequential)] struct PBI { public IntPtr R1; public IntPtr Peb; public IntPtr R2a; public IntPtr R2b; public IntPtr Pid; public IntPtr R3; }

    const uint GENERIC_RW = 0xC0000000, SHARE_RW = 3, OPEN_EXISTING = 3;
    static readonly IntPtr Invalid = new IntPtr(-1);   // INVALID_HANDLE_VALUE
    static readonly object Gate = new object();

    // Run f with this process attached to pid's console (one console at a time).
    static T With<T>(uint pid, Func<IntPtr, IntPtr, T> f) {
        lock (Gate) {
            FreeConsole();
            if (!AttachConsole(pid)) throw new Exception("cannot attach to the console of pid " + pid + " (Win32 error " + Marshal.GetLastWin32Error() + ")");
            SetConsoleCtrlHandler(IntPtr.Zero, true);   // a Ctrl+C we inject must not stop us too
            IntPtr o = CreateFileW("CONOUT$", GENERIC_RW, SHARE_RW, IntPtr.Zero, OPEN_EXISTING, 0, IntPtr.Zero);
            IntPtr i = CreateFileW("CONIN$", GENERIC_RW, SHARE_RW, IntPtr.Zero, OPEN_EXISTING, 0, IntPtr.Zero);
            try {
                if (o == Invalid || i == Invalid) throw new Exception("cannot open the console of pid " + pid + " (Win32 error " + Marshal.GetLastWin32Error() + ")");
                return f(o, i);
            } finally {
                if (o != Invalid) CloseHandle(o);
                if (i != Invalid) CloseHandle(i);
                FreeConsole();
            }
        }
    }

    // Last `lines` rows up to the cursor (or the bottom of the visible window, whichever is lower).
    public static string Read(uint pid, int lines) {
        return With(pid, (o, i) => {
            CSBI b;
            if (!GetConsoleScreenBufferInfo(o, out b)) throw new Exception("GetConsoleScreenBufferInfo failed (" + Marshal.GetLastWin32Error() + ")");
            int bottom = Math.Max(b.Cursor.Y, b.Window.Bottom), top = Math.Max(0, bottom - lines + 1);
            var sb = new StringBuilder();
            var row = new char[b.Size.X];
            for (int y = top; y <= bottom; y++) {
                uint got;
                COORD at; at.X = 0; at.Y = (short)y;
                ReadConsoleOutputCharacterW(o, row, (uint)b.Size.X, at, out got);
                sb.Append(new string(row, 0, (int)got).TrimEnd());
                if (y < bottom) sb.Append('\n');
            }
            return sb.ToString().TrimEnd('\n');
        });
    }

    public static string Title(uint pid) {
        return With(pid, (o, i) => { var buf = new char[512]; uint n = GetConsoleTitleW(buf, 512); return new string(buf, 0, (int)n); });
    }

    static INPUT_RECORD Key(bool down, ushort vk, char c, uint ctrl) {
        var r = new INPUT_RECORD(); r.EventType = 1;
        r.Key.KeyDown = down ? 1 : 0; r.Key.Repeat = 1; r.Key.VKey = vk; r.Key.UChar = c; r.Key.Ctrl = ctrl;
        return r;
    }

    // Each stroke is "vk,char,ctrl" (decimal). A stroke is a key-down plus key-up.
    public static void Strokes(uint pid, int[] vk, int[] ch, int[] ctrl) {
        var recs = new List<INPUT_RECORD>();
        for (int k = 0; k < vk.Length; k++) {
            recs.Add(Key(true, (ushort)vk[k], (char)ch[k], (uint)ctrl[k]));
            recs.Add(Key(false, (ushort)vk[k], (char)ch[k], (uint)ctrl[k]));
        }
        With(pid, (o, i) => {
            uint w;
            if (!WriteConsoleInputW(i, recs.ToArray(), (uint)recs.Count, out w)) throw new Exception("WriteConsoleInput failed (" + Marshal.GetLastWin32Error() + ")");
            return 0;
        });
    }

    // Typed text as plain character events.
    public static void Type(uint pid, string text) {
        var vk = new int[text.Length]; var ch = new int[text.Length]; var ctrl = new int[text.Length];
        for (int k = 0; k < text.Length; k++) { ch[k] = text[k]; }
        Strokes(pid, vk, ch, ctrl);
    }

    // Current directory of another process: PEB -> ProcessParameters -> CurrentDirectory.DosPath.
    // The offsets are the 64-bit layout; a 32-bit process (WOW64) has another, so it gets "".
    public static string Cwd(uint pid) {
        IntPtr h = OpenProcess(0x0410, false, pid); // QUERY_INFORMATION | VM_READ
        if (h == IntPtr.Zero) return "";
        try {
            bool wow64;
            if (IntPtr.Size != 8 || !IsWow64Process(h, out wow64) || wow64) return "";
            var pbi = new PBI(); int ret;
            if (NtQueryInformationProcess(h, 0, ref pbi, Marshal.SizeOf(pbi), out ret) != 0) return "";
            IntPtr pp = ReadPtr(h, pbi.Peb + 0x20);
            if (pp == IntPtr.Zero) return "";
            var us = Read(h, pp + 0x38, 16);              // UNICODE_STRING { ushort Length; ushort Max; pad; PWSTR Buffer }
            int len = BitConverter.ToUInt16(us, 0);
            IntPtr buf = (IntPtr)BitConverter.ToInt64(us, 8);
            if (len == 0 || buf == IntPtr.Zero) return "";
            return Encoding.Unicode.GetString(Read(h, buf, len)).TrimEnd('\\');
        } catch { return ""; } finally { CloseHandle(h); }
    }
    static IntPtr ReadPtr(IntPtr h, IntPtr a) { return (IntPtr)BitConverter.ToInt64(Read(h, a, 8), 0); }
    static byte[] Read(IntPtr h, IntPtr a, int n) {
        var b = new byte[n]; IntPtr got;
        if (!ReadProcessMemory(h, a, b, (IntPtr)n, out got)) throw new Exception("ReadProcessMemory");
        return b;
    }
}
'@

# Virtual key, character, control-key state (SHIFT_PRESSED 0x10, LEFT_CTRL_PRESSED 0x08).
$KEYS = [ordered]@{
    '1' = @(0x31, 0x31, 0); '2' = @(0x32, 0x32, 0); '3' = @(0x33, 0x33, 0); '4' = @(0x34, 0x34, 0); '5' = @(0x35, 0x35, 0)
    'Esc' = @(0x1B, 0x1B, 0); 'Return' = @(0x0D, 0x0D, 0)
    'Up' = @(0x26, 0, 0); 'Down' = @(0x28, 0, 0)
    'Shift+Tab' = @(0x09, 0x09, 0x10); 'Ctrl+C' = @(0x43, 0x03, 0x08)
}
$CAPS = [ordered]@{
    driver = 'windows-console'; version = 1; keys = @($KEYS.Keys)
    submit_optional = $true    # no Return is added for us
    works_locked = $true       # console input doesn't need a desktop; works on a disconnected Cloud PC session
    steals_focus = $false; serve = $true
}

$lastChange = @{}   # pid -> [unix time when its screen last changed, hash]  (serve mode keeps this)

function Get-ClaudeProcs {
    $all = @(Get-CimInstance Win32_Process -Filter "Name='claude.exe' OR Name='node.exe'")
    # claude.exe is the native install; an npm install runs node on the @anthropic-ai/claude-code package.
    # Not any node whose command line merely mentions "claude" (a dev server in C:\src\claude-tools, say).
    $claude = @($all | Where-Object { $_.Name -eq 'claude.exe' -or ($_.CommandLine -and $_.CommandLine -match '@anthropic-ai[\\/]claude-code([\\/]|\s|"|$)') })
    $ids = @{}; foreach ($p in $claude) { $ids[[int]$p.ProcessId] = $true }
    # Keep the outermost claude of each tree: one started by another claude, directly or through a
    # shell (claude -p from Claude's Bash tool), shares its console and isn't a session of its own.
    # Nesting needs two, so the full process table is read only then.
    if ($claude.Count -lt 2) { return $claude }
    $parent = @{}
    foreach ($p in Get-CimInstance Win32_Process -Property ProcessId, ParentProcessId) { $parent[[int]$p.ProcessId] = [int]$p.ParentProcessId }
    @($claude | Where-Object {
        $seen = @{}; $up = [int]$_.ParentProcessId; $nested = $false
        while ($up -gt 4 -and -not $seen.ContainsKey($up)) {
            if ($ids.ContainsKey($up)) { $nested = $true; break }
            $seen[$up] = $true; $up = $parent[$up]; if ($null -eq $up) { break }
        }
        -not $nested
    })
}

function Get-Tail([int]$procId, [int]$n) { [NogtCon]::Read([uint32]$procId, $n) }

function Invoke-List([int]$tailN) {
    $now = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
    $out = @()
    foreach ($p in Get-ClaudeProcs) {
        $procId = [int]$p.ProcessId
        $tail = ''
        try { $tail = Get-Tail $procId ([Math]::Max($tailN, 40)) } catch { continue }   # no console we can attach to
        $h = $tail.GetHashCode()
        # Windows has no per-console activity time, so infer it from screen changes; 0 (unknown)
        # until a change is actually seen, rather than "since nogt started".
        if (-not $lastChange.ContainsKey($procId)) { $lastChange[$procId] = @(0, $h) }
        elseif ($lastChange[$procId][1] -ne $h) { $lastChange[$procId] = @($now, $h) }
        $title = ''; try { $title = [NogtCon]::Title([uint32]$procId) } catch {}
        $s = [ordered]@{ id = "$procId"; pid = $procId; cwd = [NogtCon]::Cwd([uint32]$procId); title = $title
                         last_output = [int]$lastChange[$procId][0]; last_input = 0 }
        if ($tailN -gt 0) { $s.tail = (($tail -split "`n") | Select-Object -Last $tailN) -join "`n" }
        $out += , $s
    }
    , $out
}

function Assert-Id([string]$id) {
    if ($id -notmatch '^\d{1,10}$') { throw "bad id $id" }
    if (-not (Get-ClaudeProcs | Where-Object { [string]$_.ProcessId -eq $id })) { throw "no claude process with pid $id" }
    [uint32]$id
}

function Invoke-Send([string]$id, [string]$text, [bool]$submit) {
    $procId = Assert-Id $id
    # Text stays text: line breaks and tabs, nothing else below a space, so nothing in it can end
    # the bracketed paste early and run as keystrokes. nogt strips these too; this doesn't rely on it.
    $text = ($text -replace "`r`n?", "`n" -replace '[\x00-\x08\x0B-\x1F\x7F-\x9F]', '').TrimEnd()
    if (-not $text) { throw 'empty text' }
    # Bracketed paste for anything with a line break or a tab: typed as keys, a Tab would be a key press.
    if ($text.Contains("`n") -or $text.Contains("`t")) { $text = [char]27 + '[200~' + ($text -replace "`r`n", "`n") + [char]27 + '[201~' }
    [NogtCon]::Type($procId, $text)
    if ($submit) { Start-Sleep -Milliseconds 500; Invoke-Keys $id @('Return') | Out-Null }   # after Claude has taken the text in
}

function Invoke-Keys([string]$id, [string[]]$names) {
    $procId = Assert-Id $id
    foreach ($k in $names) { if (-not $KEYS.Contains($k)) { throw "unsupported key $k" } }
    foreach ($k in $names) {
        $v = $KEYS[$k]
        [NogtCon]::Strokes($procId, [int[]]@($v[0]), [int[]]@($v[1]), [int[]]@($v[2]))
        Start-Sleep -Milliseconds 50
    }
}

function Invoke-Host {
    # The address of the interface that carries the default route (the cheapest, if several do):
    # the LAN, not a WSL or Hyper-V switch, which have no default route.
    $route = Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue |
             Sort-Object { $_.RouteMetric + $_.InterfaceMetric } | Select-Object -First 1
    $ip = $null
    if ($route) {
        $ip = Get-NetIPAddress -AddressFamily IPv4 -InterfaceIndex $route.InterfaceIndex -ErrorAction SilentlyContinue |
              Where-Object { $_.IPAddress -notmatch '^(127\.|169\.254\.)' } | Select-Object -First 1
    }
    [ordered]@{ name = $env:COMPUTERNAME; lan_ip = $(if ($ip) { $ip.IPAddress } else { '' }) }
}

function Invoke-KeepAwake([string]$watch) {
    if ($watch -notmatch '^\d+$') { throw 'keep-awake needs a pid' }
    # A hidden helper holds ES_CONTINUOUS | ES_SYSTEM_REQUIRED until that process exits.
    $cmd = "Add-Type -Name P -Namespace W -MemberDefinition '[DllImport(""kernel32.dll"")] public static extern uint SetThreadExecutionState(uint f);'; " +
           "[W.P]::SetThreadExecutionState([uint32]2147483649) | Out-Null; Wait-Process -Id $watch -ErrorAction SilentlyContinue"
    Start-Process powershell.exe -WindowStyle Hidden -ArgumentList @('-NoProfile', '-NonInteractive', '-Command', $cmd) | Out-Null
    [ordered]@{ ok = $true }
}

function Invoke-Dispatch([string]$cmd, [string[]]$rest, [scriptblock]$getText) {
    switch ($cmd) {
        'capabilities' { return $CAPS }
        'list' {
            $i = [Array]::IndexOf($rest, '--tail'); $n = 0; if ($i -ge 0) { $n = [int]$rest[$i + 1] }
            $l = Invoke-List $n
            return , $l    # the comma keeps a 0- or 1-element list an array
        }
        'read' {
            $procId = Assert-Id $rest[0]; $n = 40; if ($rest.Count -gt 1) { $n = [int]$rest[1] }
            return [ordered]@{ text = (Get-Tail $procId $n) }
        }
        'send' { Invoke-Send $rest[0] (& $getText) (-not ($rest -contains '--no-submit')); return [ordered]@{ ok = $true } }
        'keys' { Invoke-Keys $rest[0] @($rest | Select-Object -Skip 1); return [ordered]@{ ok = $true } }
        'host' { return (Invoke-Host) }
        'keep-awake' { return (Invoke-KeepAwake $rest[0]) }
        default { throw 'usage: capabilities | list [--tail N] | read <id> <lines> | send <id> | keys <id> <key>... | host | keep-awake <pid> | serve' }
    }
}

function ConvertTo-Line($obj) { ConvertTo-Json -InputObject $obj -Compress -Depth 6 }

# Capture the pipes before any AttachConsole/FreeConsole can change the standard handles.
$utf8 = New-Object System.Text.UTF8Encoding $false
$stdin = New-Object System.IO.StreamReader ([Console]::OpenStandardInput()), $utf8
$stdout = New-Object System.IO.StreamWriter ([Console]::OpenStandardOutput()), $utf8
$stdout.AutoFlush = $true

$cmd = if ($args.Count -gt 0) { [string]$args[0] } else { '' }
$rest = @(); if ($args.Count -gt 1) { $rest = @($args[1..($args.Count - 1)] | ForEach-Object { [string]$_ }) }

if ($cmd -eq 'serve') {
    while ($null -ne ($line = $stdin.ReadLine())) {
        if (-not $line.Trim()) { continue }
        $id = $null
        try {
            $req = ConvertFrom-Json $line
            $id = $req.id
            $reqArgs = @(); if ($req.PSObject.Properties['args'] -and $req.args) { $reqArgs = @($req.args | ForEach-Object { [string]$_ }) }
            $reqIn = ''; if ($req.PSObject.Properties['stdin'] -and $req.stdin) { $reqIn = [string]$req.stdin }
            $result = Invoke-Dispatch ([string]$req.cmd) $reqArgs { $reqIn }
            $stdout.WriteLine((ConvertTo-Line ([ordered]@{ id = $id; ok = $true; result = $result })))
        } catch {
            $stdout.WriteLine((ConvertTo-Line ([ordered]@{ id = $id; ok = $false; error = $_.Exception.Message })))
        }
    }
    exit 0
}

try {
    $result = Invoke-Dispatch $cmd $rest { $stdin.ReadToEnd() }
    $stdout.WriteLine((ConvertTo-Line $result))
    exit 0
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    exit 1
}
