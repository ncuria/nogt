# nogt design

How nogt works, why it's built this way, and what was measured on the way. The README covers using it; this document covers building on it.

## 1. Principles
1. **Stay out of the agent's way.** nogt attaches to the terminals people already use. It never wraps, launches or reconfigures Claude Code, except for optional hooks.
2. **One binary per machine.** It has no runtime, container, database server or build step on the machines. A container is only an option for a hub-only deployment.
3. **The network is the boundary.** Use the LAN, or an overlay network (Tailscale, WireGuard or Twingate). nogt runs no relay and calls no third parties, apart from Web Push if you turn on notifications.
4. **Look, then type.** The UI shows what each terminal says and sends text and keys to it. Anything more must earn its place.
5. **Small, but finished.** Little on the machine; care in what you see and touch.

**Non-goals:** spawning or orchestrating agents, worktrees, task boards, session history, analytics, and per-user permissions inside one fleet.

## 2. Architecture
| Term | Meaning |
|---|---|
| **machine** | a computer running nogt |
| **hub** | the machine that serves the UI and gathers the others |
| **fleet** | a hub and its machines |

"Core" means the Go program, as opposed to the drivers. Two parts of it are packages of their own, because each is a contract with another program: `internal/driver` runs drivers and speaks the driver contract (§3), and `internal/fleet` is the hub–machine protocol and the session record the hub, the machines and the page share.

```
 browser ──HTTP on a trusted LAN, or HTTPS──▶ hub ◀──TLS, held open by each machine── machine ──▶ driver ──▶ terminals
                                               │
                                               └──▶ its own driver ──▶ terminals (unless it's hub-only)
```
- **Every machine runs `nogt serve`.** It lists its own sessions through its driver, works out Claude status, and answers the API for its own sessions.
- **The hub** also serves the UI, the Machines page and the builds, and gathers every other machine. It can be hub-only (`--driver none`), for example in a container behind a TLS proxy.
- **Every other machine joins the hub:** it connects out and holds a long-poll (`/api/machine/sync`). The hub answers at once when it has work, otherwise after about 25 s. Commands are ordinary API requests, which the machine runs against its own handler, applying its own driver and guards. Machines need no inbound port.
- **A fleet** is run by one person or a tight team. Everyone with the hub's web token can drive every machine in it.
- **TLS between machines, always.** Each hub has its own key (`~/.nogt/tls/self.key`) and a certificate made from it at each start. A machine recognizes the hub by the key's fingerprint, the **pin** (base64url SHA-256 of the public key), which its join code carries. A hub with a real certificate (`--tls-dir`) or behind a TLS proxy (`--behind-proxy`) has no pin, and machines verify its certificate normally. The hub refuses machine requests that didn't arrive over TLS.
- **One port for both.** The first byte of each connection decides: `0x16` (a TLS handshake) goes to the TLS side, anything else to plain HTTP, which browsers may use on a trusted LAN. The same handler serves both. Cookies and links follow the actual connection. With a real certificate (`--tls-dir`) the plain side only redirects to HTTPS, apart from `/healthz` for `nogt run`'s health check, and HTTPS answers carry HSTS for a day (it covers every port on the name). Commands from the hub run in-process and are never redirected. A passing accept error (out of file descriptors, say) is waited out with backoff rather than closing the port.
- **Protocol versions:** `/api/info`, every sync and the hub's replies carry an integer `proto`, starting at 1. A hub refuses a machine whose `proto` differs ("this machine runs an incompatible nogt; reinstall it"), and a machine waits rather than act on a hub's reply in another version. Change `proto` whenever the hub-machine messages change incompatibly.

## 3. Drivers (the platform boundary)
All platform-specific code lives in drivers. These are separate programs (`nogt-driver-<name>`, or `.ps1` on Windows), embedded in the binary and unpacked to `~/.nogt/drivers/embedded-<hash>/` on first use (a folder per set of drivers; ones nobody has used for a day are removed). A driver you install yourself goes in `~/.nogt/drivers/` (not in an `embedded-` folder) and takes precedence over the embedded one.

Output is JSON on stdout. Errors go to stderr with a non-zero exit.
```
capabilities           {driver, version, keys[], submit_optional, keys_add_return, works_locked, steals_focus, serve}
list [--tail N]        [{id, pid, cwd, title, last_output, last_input, tail?}]     (one bulk read for all sessions)
read <id> <lines> [--screen]  {text}            (--screen: the visible screen only, as list --tail)
send <id> [--no-submit]  (text on stdin)
keys <id> <key>...
host                   {name, lan_ip}                 optional
keep-awake <pid>       hold idle sleep off while <pid> lives   optional
serve                  JSON lines: {"id","cmd","args","stdin"} -> {"id","ok","result"|"error"}
```
- **`version` is the contract's version,** now 1. The core refuses a driver that reports any other, rather than half-understand it.
- **`id` belongs to the driver:** a tty name on macOS, a pid on Windows, a pane id in tmux. The core qualifies it as `machine:id`.
- **The core always uses `serve` mode** when the driver offers it. Starting a process per request costs about 120 ms; a running driver answers in roughly 10–30 ms. The core restarts a driver that dies or hangs. A read that fails in serve mode is tried once more as a process of its own; input never is, since it may have been typed already. When a read gets no answer at all, the terminal app has most likely stopped responding. Further requests can't help it and would only queue behind the stuck one, so reads pause for 30 seconds, doubling to at most 5 minutes, until one is answered; input a person sends is still tried. A call that takes over 2 seconds is logged (at most once a minute).

### 3.1 macOS: `terminal-app` (JXA)
- **Discovery:**
  - `ps` finds the `claude` processes that have a tty, and `node` processes running the `@anthropic-ai/claude-code` package (an npm install; that case is checked against a sample process list, not yet on a machine with npm Claude);
  - one Apple Event per property lists every Terminal tab. A tab whose process has ended stays open with no processes but still reports its old tty, which macOS gives to the next new tab, so tabs with no processes are skipped: otherwise that tab would be taken for the new tab's session, listed twice, and its screen read, or keys typed, in place of the live one;
  - `lsof` gives each process's cwd, cached per pid.
- **Activity times:** from the tty device, as `w` does it. Its mtime is the last output, its atime the last input. Transcript mtimes are unreliable: they're shared per folder and touched by unrelated activity.
- **Input:** `do script "<bytes>" in tab`. It works on a locked screen, never changes focus, and needs only Terminal's own Automation permission (when nogt is started from Terminal).
  - **The catch: Terminal appends Return to every `do script`.** So every key arrives as "key, then Return" (`keys_add_return`).
  - **Number keys choose a menu option by moving to it:** 1–5 send Down × (n−1), and Terminal's Return chooses it. Claude's menus start on option 1. Typing the digit would choose it and move on at once, and Terminal's Return would then answer whatever came next: the next question of a multi-question prompt (measured on Claude Code 2.1.347). Several printable keys in one `do script` are read as text, not keys, but escape sequences such as Down are read one by one.
  - **Text goes in as a bracketed paste followed by a separate, delayed Return.** Claude treats a long burst as a paste, and a Return inside a paste is a newline, not "send".
  - **Guided answers** (`answer.go`): when Claude asks several multiple-choice questions at once (its `AskUserQuestion` tool), the terminal shows a wizard, a tab per question and then a Submit step, which keys sent with a Return each can't drive one at a time. The terminal keeps its wizard, so nobody at the desk is blocked; nogt's `PreToolUse` hook keeps the tool's input (the questions, headers, options and multiple-choice flags; nothing else's input is kept), the page collects the answers in a form, and the machine types them in. The question counts as pending while that `PreToolUse` is the session's newest hook event other than a notification (Claude notifies while its prompt waits), and only while the screen shows its tab row: cancelling sends no hook event. Each step is a few Up, Down or Right presses and then one Return, the shape every macOS send has (`seq` in the driver; Windows sends the same keys and its own Return). Measured on Claude Code 2.1.347: Return chooses the highlighted option and moves on; in a multiple-choice question it toggles the highlighted box, and on Next it moves on; on "Type something else" it opens a text box, answered by a paste and Terminal's Return (only that one: a second would answer the next question; if the paste took it as a newline, one more is sent); on the Submit step it submits, or cancels on Cancel. Moves are counted from the highlighted row as the screen shows it, steps start from the question shown (answers given at the desk stand), and the machine reads the screen before each step; before the Return that submits, the Submit step's own summary must match the answers, or it stops and leaves the prompt as it is. Each step is logged. It depends on how Claude Code draws this prompt: a tab row that doesn't match the recorded questions means no **Answer**, and the keys remain.
  - **Up and Down are omitted:** with the Return Terminal adds, an arrow would also pick a menu item. Tab, Right and Left are offered, labeled as followed by Return: "move to the next field and press Return", which is what a form's Submit needs.
- **Reading:** `contents` is the visible screen, `history` the scrollback, fetched only when more lines are asked for than are on screen.
- **Keep-awake:** `caffeinate -i -w <pid>`.

### 3.2 Windows: `windows-console` (PowerShell 5.1 + inline C#)
- **Discovery:** CIM finds `claude.exe` processes, or `node.exe` running claude, keeping the outermost of each tree. The cwd comes from the process's PEB, and the title from the console.
- **Reading and typing:** the driver attaches to the target's console (`AttachConsole`), reads its buffer (`ReadConsoleOutputCharacter`), and writes key events (`WriteConsoleInput`). It ignores Ctrl+C while attached, so an injected Ctrl+C can't stop the driver itself.
  - **Works for classic consoles and Windows Terminal tabs** (ConPTY).
  - **Under Windows Terminal, only the visible screen is readable:** the scrollback lives in the Terminal app, not the console.
- **No Return is appended,** so ↑ and ↓ work and text can be placed without submitting.
- **Activity:** a session's activity time is when its screen last changed. It's unknown until a change is seen.
- **Keep-awake:** `SetThreadExecutionState`, held by a hidden helper process.

### 3.3 Planned: `tmux`
For Linux and WSL: `send-keys` and `capture-pane`.

## 4. The core
- **Sessions:**
  - A background refresher keeps every local screen fresh: about every second while anyone (a phone, or someone looking through the hub) is looking, and every 10 s otherwise.
  - Screen reads are answered from that copy.
  - The merged list is served stale-while-revalidate.
  - **Reads accept a list up to 30 s old. Writes to a local session need one at most 3 s old,** so input never reaches a tab whose Claude has exited. Every machine applies the same check to its own sessions.
- **Status:** from the newest hook event whose ancestor-pid chain contains the session's pid. Otherwise it's read from the screen: a numbered "Do you want to…" menu with the `❯` cursor means it needs you, and "esc to interrupt" means running.
  - **`Notification` with `permission_prompt` → needs approval.**
  - **`idle_prompt`** (Claude's nudge after about 60 s of quiet) → done, not "needs you".
  - **`UserPromptSubmit`, `PreToolUse`, `PostToolUse`** → running. **`Stop`** → done.
- **Previews** drop Claude's input box (between the last two rules) and the footer below it.
- **Guards:**
  - Keys must be in the driver's list.
  - A second Esc within 2 s is refused, because Esc Esc opens Claude's rewind menu and the appended Return would confirm it.
  - Text isn't sent while the session's screen shows a permission menu: what's typed would go to the menu, and the Return after it would pick whichever answer is highlighted. The keys answer it. This goes by the screen alone: hooks can lag behind it either way (a "needs approval" lingers until Claude's next hook event; a "running" can still stand when the menu is already up). The session's status follows the screen too when a hook's "needs approval" has no menu behind it.
  - Text must be non-empty.
- **Hooks:** `nogt hook` records the event, session, cwd, a short detail, the tty and the ancestor-pid chain to `~/.nogt/nogt.db` (SQLite, in WAL mode so the hook and nogt's once-a-second read never wait on each other). It never prints and always exits 0. Claude waits for it on every tool call, so it's kept quick: the pid chain comes straight from the kernel on macOS (`sysctl`) and from a process snapshot on Windows; on Linux it's one `ps` call. A read that fails is logged once and status falls back to the screen.
  - `nogt hook --install` merges itself into `~/.claude/settings.json`, or `$CLAUDE_CONFIG_DIR/settings.json` when that's set, since Claude Code then reads its settings from there.
  - The hook is the binary's path and the argument `hook`, which Claude Code runs directly, with no shell. A shell line would need quoting that differs by platform (on Windows, Claude runs hook commands in Git Bash when it's installed and in PowerShell when it isn't). `nogt install` on Windows points the hooks at the installed copy. Bare `nogt` exits 1, not 2: a Claude Code too old to pass the argument would otherwise read its exit as "block this tool".
  - **New sessions use the hooks; a running session picks them up once you open `/hooks` in it** (Claude Code reads its hooks at start), which `hook --install` says.
- **Files (read-only):** `/api/changes` runs `git status` and `git diff HEAD --numstat` in the session's working directory, covering staged, unstaged and untracked files (up to 500); `/api/diff` returns one changed file's diff (capped at 400 KB). `/api/files` lists what `git ls-files --cached --others --exclude-standard` lists (up to 5000), plus the repo's name, a web link for its remote (`git@host:me/repo.git` and the like become `https://host/me/repo`; credentials in the remote are dropped) and the first line of prose from a top-level README, each only when there is one, and `/api/file` returns one of those files (capped at 512 KB; binary files and symbolic links are described, not shown). Every path must be in git's own list: nothing ignored, nothing outside the repo, no arbitrary paths, and links are never followed out of the repo (reads go through `os.Root`, and the file opened must be the one checked). A hub forwards all four to the machine that owns the session, which logs each file and diff viewed. The page shows the list a folder at a time, built from that one list: a path to the folder, tappable to go back up; what changed in and below it, at the top and foldable; then its folders (each with its file count, and how many of them changed) and its files, sorted as Finder sorts (`file2` before `file10`). Search covers the folder shown and its subfolders (from the top, the whole repository), with paths shown from that folder; a button clears it. Going into a folder starts at its top; going back up, or back from a file, returns to where that folder was left. The page formats Markdown itself (headings, lists, code, tables, links; everything escaped first), and links to other files in the repo open in the viewer.
  - **What git ignores ("Ignored," off by default):** files Claude writes outside git, such as notes or a plan, are otherwise out of reach. With `ignored=1`, `/api/files` adds `git ls-files --others --ignored --exclude-standard --directory` for the session's folder (its path within the repo bounds the list), which names a folder git ignores whole once (`node_modules/`) without reading it; a folder without git lists its own entries instead. `/api/dir` reads one folder that list reaches, when it's opened (up to 2,000 entries), so a `node_modules` costs nothing until you go into it. `/api/file?ignored=1` opens one file the list reaches. Each path is checked against a fresh list, and reads go through `os.Root`, as for any file. Opening one needs a step-up (`stepup.go`); for a session on another machine, the hub checks it and adds `vouch=1` to what it forwards, which the machine believes only on a request from its hub (`inProcessKey`). Each is logged as an ignored file viewed. The page dims and tags ignored entries, merges them into each folder, and reads an ignored folder when it's opened; search covers the ignored files listed so far and those in the ignored folders opened so far, and says so. An ignored file's contents blur after a minute without a touch, key or scroll, and at once on `visibilitychange` to hidden or `pagehide`; **Show** (in the header, and centered over the blurred contents, kept in view as they scroll) shows them again after `GET /api/stepup/check`, which asks for a step-up only once the last one has ended; **Hide** blurs them on request. A touch, key or scroll only restarts the minute, never redraws the buttons (a press that replaced what was under the pointer would lose its click).
- **Last active** means someone did something: your last input, the last hook event, or output while the session was running. Idle sessions redraw now and then (recaps, update notices), and that output doesn't count.
- **Grouping:** by status, machine, recent activity, or parent: the name of the folder containing the session's folder (`exp` for `~/dev/exp/nogt`, `repos` for `C:\source\repos\Thing`). Nothing assumes a folder layout. A session at the top of a drive has no parent. The page works this out from the path, so every machine's sessions are labeled the same way.

## 5. Fleet operations
- **Join:** on a device that's already logged in, the hub's Machines page makes a **join code**, `nj1.<secret>.<pin>`, plus a one-time link (30 minutes, single use) to the new machine's build and that build's SHA-256 (`POST /api/join-token {machine, platform}`). The hub stores only the secret's SHA-256, in `join-tokens.json`, with the time the code stops working if nobody uses it (24 hours); a machine's first connection clears that, so a used code lasts until the machine is removed. The trash icon on a machine's card on the Machines page (`POST /api/machines/remove`) or `nogt machine remove` deletes the entry, and the hub also answers any long-poll the machine is holding, so it's cut off at once. A machine whose code the hub doesn't accept (removed, expired or mistyped) is answered 401; it says so in its log once and checks again every 10 minutes, and a build on trial isn't blamed for it. The hub also makes a **setup link** (`/s/<code>`, single use, 30 minutes, about 50 bits, lookups rate-limited), which the new machine opens to see its commands; the hub builds them from the address that link was opened with, so they work from the new machine's side. The new machine downloads with the link, checks the hash, and runs `nogt join <hub-url> <join-code>`, which saves `join.json` (hub, secret, pin). It tries the code once first. A definite "no", one retrying can't fix, is refused on the spot, so a typo shows up now rather than later in a log: a code the hub doesn't accept, a server whose key isn't the code's pin, a certificate that can't be verified for the address given, an address where nothing speaks TLS (the wrong port), or a hub that speaks another protocol (which couldn't update the machine either). A hub it can't reach doesn't stop the join, and the machine keeps trying. It never logs in, so the web token never reaches it. The hub URL must be `https://`, which every hub supports. On the hub itself, `nogt machine add <name>` prints the join command, reading how machines reach the hub from `hub.json`, which `nogt serve` writes; for a machine that has already joined, it needs `--replace`, as the page asks first.
- **A machine trusts only the hub it joined.** Only `nogt join`, on the machine, writes `join.json`, and the machine never accepts a command that touches it.
- **Joining again, on a machine already set up** (its code was replaced): a joined `nogt serve` holds `join.lock` and says in `join-running.json` whether something supervises it. `nogt join` then only saves the new code and says so, rather than starting a second copy; the running copy checks `join.json` every few seconds and, when it holds a new code, exits so its supervisor (`nogt run`, or the Windows background task) starts it with that code. One started by hand logs that it needs restarting. The Machines page shows this one command when you replace a joined machine's code. Moving machines to another hub, or changing how the hub proves itself (a real certificate, a proxy, a lost `tls/self.key`), means joining each machine again.
- **How a machine works with its hub:**
  - **One long-poll is always open.** As soon as one returns, the next starts. A new one takes over from any older one the hub is still holding (after a dropped Wi-Fi or a sleeping laptop, the old one waits on a dead connection): the old one answers at once with no commands and `superseded: true`, so none are written into a dead socket. A live copy that reads `superseded` is a second nogt with the same join code: it backs off 15–30 s, logs it once, and says so in its syncs for the next two minutes (`duplicate: true`), which the Machines page shows as "connected from two places". Takeovers alone don't count: a machine whose connection keeps dropping makes them too, but never reads them.
  - **Commands run as they arrive:** reads (`tail`, `changes`, `diff`, `files`, `file`) in parallel, up to four at a time; writes (`send`, `keys`) to one session in the order they came; updates on their own.
  - **Each answer goes back on its own** (`POST /api/machine/results`) as soon as it's ready, so a slow Files listing never holds up the live screen.
  - **Report-only syncs:** whenever the machine's sessions or their statuses change, it sends a sync with `hold: false`, which the hub records and answers at once. That's how a "needs you" reaches the hub, and its notifications, within about a second.
- **A machine that goes quiet:** after 45 s without a sync the hub marks it offline. Its sessions stay in the list as it last reported them, marked offline, greyed out, grouped under "Offline" and never counted as needing you; opening one shows its last preview. Anything asked of it gets `503` "<machine> is offline (last seen … ago)", which the page shows in a lasting bar above the screen. Times are relative, since the hub's clock and time zone may not be the reader's.
- **Updates:**
  - `scripts/dist.sh` builds every target and writes `manifest.json` (version, SHA-256, size).
  - The hub offers a build only when it's newer: numbers compare numerically, and a release beats any dev build of the same version.
  - **Pressing Update:**
    - the machine gets a one-time download link (5 minutes, single use) in `POST /api/self-update {version, sha256, url}`, and fetches the build from its hub over the same pinned TLS;
    - the machine refuses a build that isn't newer than its own, and a second update while one is under way (the hub applies the same rules to itself);
    - it downloads the build, checks the SHA-256, and installs it (below), then exits;
    - its supervisor starts the new version.
  - **Installing a build:** written and synced under a temporary name, then switched in. On macOS and Linux that's one atomic rename, with the running build kept as a hard link, `<bin>.prev`. Windows can't overwrite a running `.exe` but can rename it, so the running one is renamed to `<bin>.prev` first (a scan can briefly lock a new `.exe`, so renames are retried). Either way a marker, `<bin>.trial`, says the new build is on trial.
  - **On trial until healthy (`upgrade.go`):** a build is proven once a server started from it, after its trial began, has run for a minute and become healthy. A hub becomes healthy when it serves; a machine that joins a hub becomes healthy when it has reached the hub and they speak the same protocol, so a build that starts but can't reach its hub isn't proven. Healthy is a shallow check on purpose: it asks whether the machine can still be reached and updated again, not whether every feature works. A build with a broken Files view, say, is still proven; the fix is the next build. Each server keeps its own note of its health (`~/.nogt/health/<pid>`), cleared when it starts and read by its supervisor, which also reads it when the server ends. A server from before the trial (the old one, still finishing after an update) proves nothing. Proving ends the trial (the marker goes) and deletes the kept build; on Windows, where the kept build may still be running (a supervisor's own image), it goes when a supervisor next starts with no build on trial.
  - **Rollback:** the supervisor puts the kept build back, and leaves a note which the server reports to the hub like any failed update, in two cases:
    - three failures while the build is on trial, counted per build. A failure is a crash, a server that never becomes healthy within 5 minutes, or, under `nogt run` serving a port, one its health check had to kill for hanging. A clean exit (the old server leaving after an update) and an exit for reasons outside the build (its port taken, its token unreadable: exit code 3) aren't failures, though they don't reset the count either;
    - a trial that has gone on for 5 minutes without the build ever being healthy, however its servers ended (a build that exits cleanly at every start is as stuck as one that crashes). Only time awake counts: the supervisor looks at least every 10 s, and a longer gap between looks (the machine asleep) counts as 30 s, whatever the system clock does during sleep. A joined machine whose server can't connect to the hub at all (no connection, its name can't be looked up, or a proxy answering 502-504 because the hub is down) is given up to 3 hours: that's the network, not the build. Its latest attempt decides: one that reached the hub and failed (a TLS check, another error answer, a timeout, another protocol) ends that excuse.
  - **A second update during a trial** replaces only the build on trial; the kept build stays the last proven one.
  - **The hub waits 8 minutes** for word of an update it sent, longer than a machine takes to roll back a build that never gets healthy, so the Machines page shows the machine's own reason. Meanwhile, a machine that's gone quiet is shown as such, with the time the hub stops waiting. Past that it shows its guess ("no word… it may be offline"), and the machine's report still replaces it when it comes.
  - **A failure names the build it's about** (the trial marker records the version on trial, and the rollback note carries it), so the hub takes a failure only for the update it sent: a late report of an earlier one, from a laptop that slept through its trial, say, isn't mistaken for it.
  - **`nogt run` becomes the new build too,** but only once it's proven, whoever proved it, so a broken build can't take the supervisor down. It hands its pidfile lock across that re-exec, so no second `nogt run` can start in between.
  - **A hub in a container always runs its image's own binary.** It's updated by replacing the image (the image declares `NOGT_CONTAINER=1`, and the Machines page says so instead of offering Update for it); it still updates every other machine.
  - **Update all** (`/api/machines/update-all`) updates every online machine that's behind and the hub last, after the others finish or 4 minutes pass, because the machines download from it. `scripts/deploy.sh` builds, copies the builds to the hub and calls it.
  - **The hub tracks each update it sends,** so every device sees the same state and a second press is refused while one is under way. It ends when the machine reports the new version (done), reports a new update error (failed, with that error and a Try again button), or stays silent for 3 minutes (failed). Machines keep their last update error and send it with their info. The state is in memory, so a hub restart forgets it.
- **Windows keeps a running binary locked:** the background task keeps running the file it started from, so when `.prev` is still that file, an update keeps the proven build under a fresh name (`.prev-<n>`), and a build set aside during a trial goes to `.old-<n>`. Both are deleted once a build is proven, or at a later start if still running.
- **Supervisors:**
  - **macOS: `nogt run`.** It restarts on exit, on failed health checks, on a LAN-address change, and on a renewed certificate. `--join` skips the port checks.
  - **Windows: `nogt install`,** a per-user scheduled task at logon. It runs `nogt service`, which hides its console and supervises the server, started as a child process with no console.
  - **Starting from a GUI session matters:** on macOS the driver must inherit Terminal's Automation permission, and on Windows it must run in the user's own session to reach their consoles.

## 6. Notifications and home-screen install
- **The page installs to the home screen:** a manifest, icons, and a service worker used only for push. It does no offline caching.
- **The hub sends the alerts.** It watches the merged session list and notifies when a session **starts** needing someone: a permission prompt, or another question. It never notifies for idle nudges, for states that already existed when it started, or more than once in 90 s for the same session.
- **The sending is standard Web Push, written with Go's standard library:**
  - **VAPID (RFC 8292):** an ES256 token, with a key in `~/.nogt/vapid.pem` (PKCS#8).
  - **Encryption (RFC 8291):** `aes128gcm`, so the vendor's push service carries a message it can't read.
  - **Subscriptions** are kept in `~/.nogt/push.json`, and expired ones (HTTP 404/410) are dropped.
- **Machines report changes at once** (report-only syncs), and the hub looks for alerts whenever a machine reports, so alerts aren't held back by the long-poll.
- **iPhone:** push works only from the home-screen app, and the permission prompt must come from a tap (the bell).

## 7. Security model
See [SECURITY.md](../SECURITY.md). In short:
- **The web token is remote control.** It's a cookie (HttpOnly, SameSite=Lax, Secure over HTTPS or behind a proxy). Logins are rate-limited.
- **Requests are checked:** cross-site and non-JSON writes are refused.
- **What nogt binds:** one address, never all interfaces, except in a container.
- **Join codes** are machine-scoped and stored hashed. A new code for a name replaces its old one. For a machine that has already joined, that disconnects it until it joins again with the new code (how a machine whose setup was lost comes back), so the hub makes one only when the request says `replace`, which the page sends after asking. The hub remembers that a name has joined before (`joined` in `join-tokens.json`), so a second new code, made before the machine used the first, still comes with the one-command rejoin, without asking again: that machine is cut off already. Machines talk to the hub over TLS only, checked by the hub's pin or certificate.
- **Downloads** use one-time links, and builds are pinned by SHA-256.
- **Step-up** (`stepup.go`, like GitHub's sudo mode): a fresh check that it's you before a sensitive action, against a lost or borrowed phone or a glance over the shoulder, not against the user, who can ask Claude for anything.
  - **Protected:** removing a machine; making a join code (for any machine: many hubs only ever have one, so exempting the first would mean most never ask); adding or removing a passkey; turning step-up off; opening a file git ignores (and showing it again once it has blurred).
  - **How:** a passkey (`POST /api/stepup/passkey`), or the login token entered again (`POST /api/stepup`), in a password form whose username names the hub (`nogt @ <host:port>`), as the login page's does, so a password manager fills it. Attempts share the login's rate limit, and are logged.
  - **Checked by the hub, not the page:** a step-up is a cookie (HttpOnly, SameSite=Strict) holding its expiry, 5 minutes on, and a signature with a key derived from the web token, so a new token ends every step-up. The hub checks it on each protected request, and answers 403 `step_up` (saying whether it has passkeys) without one; the page then asks and sends the request again.
  - **One first-time case:** the first passkey is exempt within 5 minutes of logging in, since a passkey would pass every later step-up and needs proof that it's you, which a fresh login is. For that, login sets a second cookie (`nogt_in`), its time signed like a step-up. Logging in isn't a step-up: it exempts nothing else.
  - **A setting,** on by default, kept on the hub (`settings.json`, beside the token), on the Settings page. Turning it off needs a step-up; turning it on doesn't.
- **Passkeys** (`passkeys.go`, `webauthn.go`, `cbor.go`): WebAuthn, verified by nogt with Go's own crypto and a small CBOR reader, no added dependencies. They log in (`/login/passkey`) and confirm a step-up, and are added and removed on the Settings page; the hub keeps their public keys in `passkeys.json`. Registration asks for discoverable passkeys (so logging in needs no username) and no attestation. Each use answers a one-time challenge (2 minutes, one purpose), and the hub checks the client data's type, challenge and origin, the authenticator data's RP ID hash (the host the page was reached by) and user-present flag, the signature (ES256, EdDSA or RS256; an EC key must be on its curve), and that the counter, where kept, only goes up. They need a secure page with a domain name, so the page offers them only there; the token always works, and is the way back in after losing a passkey (`nogt url` on the hub prints it).

## 8. Evidence log (measured, 2026-11 and 2026-12)
- **Typing into a Terminal.app tab on macOS:** the goal was to reach one specific tab, without taking focus, while the screen is locked. Each method was tried against a stand-in program that logged every byte it received, and the chosen one against real Claude Code sessions.

  | Method | Result |
  |---|---|
  | Terminal's `do script "<text>" in tab` | **Chosen.** Every byte arrived as sent: escape sequences, control characters, UTF-8, bracketed paste. Works on a locked screen, with no focus change. Terminal always appends a Return, which becomes the submit after a bracketed paste and was harmless after `Shift+Tab` and after a menu choice in a live permission prompt. |
  | Clipboard + paste through System Events | Needs Accessibility permission, takes focus by design, and can't work on a locked screen. |
  | `ioctl(TIOCSTI)` | Refused (`EACCES`) without root; a root helper was ruled out. |
  | `CGEventPostToPid` to Terminal | Not pursued: needs Accessibility permission and may raise the tab's window. |
  | tmux `send-keys` | Works, but it's an extra tool nogt doesn't require; it remains the planned Linux driver. |
  | A wrapper that owns the terminal (a `nogt claude`-style launcher) | Works anywhere, but wraps the agent, which nogt avoids. |
- **`Esc` and `Ctrl+C` with Terminal's appended Return (2026-12-01, a real Claude Code session, checked against nogt's log and Claude's prompt history):**
  - On an idle session with an empty box, `Esc` and `Ctrl+C`, each followed by `Return`, sent nothing.
  - While a task ran, `Ctrl+C` stopped it and its own appended Return sent nothing.
  - What can send something is a separate `Return` afterwards. Claude puts an interrupted message back in the box, and a `Return` one second later sent it again. In the same way, `Esc` on an unsent draft in the box added a line break (`Esc` then Return reads as Alt+Return), and the next `Return` sent the draft. Look at the box before pressing `Return`.
- **How long a hook call takes (2026-12-01, macOS, Apple silicon, 100 calls of `nogt hook` with a sample event):** about 105 ms median when the pid chain came from `ps`, which alone took about 97 ms; 5.3 ms median (6.4 ms at the 90th percentile) reading it from the kernel. The first call, which creates the database, took about 0.3 s.
- **Updates rolled back on real machines (2026-12-01):** a Mac under `nogt run --join` and a Windows PC under `nogt install`, both joined to a container hub. Each broken build went to both at once; times are from the update to the previous build serving again.

  | Broken build | Mac | Windows |
  |---|---|---|
  | Exits 1 at start | 9 s (three failed starts) | about 30 s |
  | Crashes at start (a Go deadlock) | about 15 s | about 45 s |
  | Hangs at start | 5 min (stopped as never healthy) | about 5 min |
  | Exits 0 at every start | 5 min (never healthy) | about 5 min |
  | Runs, but its syncs fail (the hub answers 405) | 5 min (never healthy) | about 5 min |

  Mac times are from the supervisor's log; Windows times are from the hub's view, polled every 10–15 s, so they're good to about ±15 s. Each machine then told the hub why ("failed 3 times on trial" or "never became healthy in 5m0s"). A good build was proven on both after a minute healthy, and a broken build sent after it was rolled back to that build, not the one before.
- **Terminal's Accessibility interface offers plain text only.** There's no attributed or RTF text, so native colors aren't available without screen capture.
- **Latency:** a Twingate round trip is about 55–180 ms, and HTTP keep-alive removes a TLS handshake per poll. A driver in `serve` mode reads a screen in about 10–30 ms.
- **A screen read through the hub (2026-11-30, `0.1.0-dev`, 20 reads of 160 lines each, median / 90th percentile):** with the browser reaching the hub through Twingate (about 100 ms on its own), a machine on the hub's LAN answered in 110 / 141 ms, and a machine that itself reaches the hub through Twingate in 153 / 155 ms. So the machine's leg costs about 10 ms on a LAN and about 50 ms over the overlay. How fast a "needs you" reaches the hub through report-only syncs hasn't been measured live yet.
- **The hub in a container** works behind nginx/Proxy Manager with `--behind-proxy`. It needs a read timeout above the 25 s long-poll; 60–90 s works.

## 9. Next
- **Guided answers for Claude's other menus** (permission prompts, plan approval), where the hook can also see what's being asked: the same reading of the screen and the same steps (see Input).
- **A Conversation view, read from Claude Code's transcript.** The terminal holds only part of a conversation: Claude redraws its screen in place, and a resumed session (`claude --resume`) shows a recap, not the earlier exchange. So scrolling back in the screen view soon reaches the shell's own history. Each session's transcript (`~/.claude/projects/<folder>/<session-id>.jsonl`, whose path the hooks receive) has all of it. The view would be read-only, with your messages, Claude's replies, tool calls in brief, and search; scrolling back past the screen would continue there. To keep in mind:
  - A transcript holds whatever Claude read, `.env` files and printed tokens included: what Files shows only behind a step-up, and secrets that were never in a file. That isn't new power (the token can already ask Claude to print a file), but it is new exposure. So when it's built, tool results would stay collapsed until tapped (and be logged, like file views), likely behind the same step-up and blur as ignored files, and SECURITY.md would say plainly what this view can show.
  - The path comes from hook input, which any local process can send: read only regular files under Claude's `projects` folder, through `os.Root`, matched to the session by its id.
  - The format is Claude Code's own and changes between versions: skip records it doesn't know, say when part of a transcript can't be read, and test against a saved sample.
  - Transcripts run to many MB: read from the end, a page at a time, as the screen's scrollback does.
- A `tmux` driver (Linux, WSL).
- Tappable file paths in the terminal view, opening that file in Files.
- `nogt show <file>`: Claude (or you) sends a file to the phone, opening it in Files, perhaps with a notification.
- **OS code signing.** Releases already carry signed build provenance (GitHub build attestations: `gh attestation verify <file> -R ncuria/nogt`). What's missing is the operating systems' own signing: Apple notarization (a Developer ID signature), so macOS doesn't warn when nogt first runs, and Windows Authenticode, so SmartScreen doesn't. Both need a paid certificate, and secrets in the release workflow.
- An optional native-styling view, built only if a permission-free way appears.
