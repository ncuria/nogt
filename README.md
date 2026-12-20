# nogt

**Watch and nudge your Claude Code and Codex sessions on all your machines, from your phone or any browser.**

Run `claude` in Terminal.app or PowerShell, or `codex` in Terminal.app. nogt discovers your sessions, streams them over your LAN or Tailscale/WireGuard network, lets you review and interact with them, and alerts you when an agent gets stuck on a permission prompt: no `tmux`, no IDE wrappers, and no cloud relays.

- **No change to how you run your agents:** nogt reads and types into Terminal.app through its scripting (JXA) on macOS, and the console itself through `AttachConsole` on Windows.
- **Single ~13 MB binary:** self-contained Go executable with embedded UI, platform drivers, and TLS fleet management.
- **Built for mobile:** one-tap permission keys, live git diffs, and push notifications when a session needs you.

<p align="center">
<picture><source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/sessions-dark.png"><img src="docs/screenshots/sessions.png" width="200" alt="Every session, grouped by status, with the two that need you first"></picture>
<picture><source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/session-dark.png"><img src="docs/screenshots/session.png" width="200" alt="One session: its live screen, a permission prompt, and the keys to answer it"></picture>
<picture><source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/files-dark.png"><img src="docs/screenshots/files.png" width="200" alt="The session's repository: what changed, then its folders and files"></picture>
<picture><source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/machines-dark.png"><img src="docs/screenshots/machines.png" width="200" alt="Machines: versions, status and one-tap updates"></picture>
</p>

```
   phone / laptop browser
            │  your LAN, or an overlay such as Tailscale or WireGuard
            ▼
        nogt hub  ── gathers every machine, serves the UI and the builds
       ▲    ▲    ▲
       │    │    │   each machine connects out to the hub over TLS
  desk-mac laptop office-pc     each runs `nogt`: reads its own terminals, types into them
```

*Ногт* (nogt, pronounced "nokht") is Mongolian for a simple rope halter, used to lead a horse without a bit.

## What you get
- **Every session at a glance:**
  - grouped by status, machine, parent folder, or recent activity;
  - "needs you" first, with a two-line preview, branch and last-active time per session, and whether it's Claude Code or Codex;
  - search and filter chips (by agent too, when both Claude Code and Codex are running).
- **A session view:**
  - the live screen, with scrollback;
  - a message box (sending always submits);
  - the keys a prompt asks for:

    | Platform | Keys |
    |---|---|
    | Everywhere | `1`–`5` `Return` `Shift+Tab`; set apart, `Esc` (a second within 2 s is refused) and `Ctrl+C` (asks first) |
    | Windows | also `↑` `↓` |
    | macOS | also `Tab` `→` `←`; every key is followed by Return, which Terminal adds to everything typed, so a number chooses that option of the menu shown |
  - when Claude asks several multiple-choice questions at once, **Answer** opens them as a form; nogt types the answers into Claude's prompt and submits once its summary matches (needs the hooks, below). On macOS and Linux, if your last message to that session came through nogt, or it's open on your phone when Claude asks, its hook holds the questions for you instead, and your answers go straight to Claude; the terminal says so, and any key there brings the prompt back to the desk;

  - **Files:** the session's git repo, read-only. Browse it a folder at a time, with what's changed since the last commit (with diffs) at the top, and a count on each folder of what changed inside it; or search the folder you're in and everything below it. Markdown such as a README is formatted for reading. Files git tracks or would add; **Ignored** also lists what git ignores, and opening one of those asks you to confirm it's you.
- **Works while you're away:** on a locked Mac or a disconnected Windows session, without stealing focus. It keeps machines awake (the display can still sleep).
- **Notifications and a home-screen app:** add nogt to your home screen and tap the bell to be told when a session needs you. Needs HTTPS; on iPhone, open it from the home screen. Alerts say only which machine and folder, and travel encrypted through your device vendor's push service.
- **Improved status tracking, optionally:** from Claude Code's or Codex's hooks. Without hooks, it's read from the screen.
- **All your machines in one place:** each machine joins your hub by connecting out to it, so it needs no open port, whether it's on your desk, behind NAT or in the cloud. **Update** buttons ship new builds to every machine.

## Quick start: one Mac
Requirements: macOS, with Claude Code or Codex running in **Terminal.app**. In Terminal.app, download nogt from the latest release and check it against the release's checksums (`nogt-darwin-amd64` on an Intel Mac):
```sh
mkdir -p ~/.nogt/bin && cd ~/.nogt/bin
curl -fsSLO https://github.com/ncuria/nogt/releases/latest/download/nogt-darwin-arm64 \
     -O https://github.com/ncuria/nogt/releases/latest/download/SHA256SUMS
shasum -a 256 -c --ignore-missing SHA256SUMS && mv nogt-darwin-arm64 nogt && chmod +x nogt && cd
nohup ~/.nogt/bin/nogt run >/dev/null 2>&1 &     # keep it running
~/.nogt/bin/nogt url                               # the login link
```
Open that link on your phone, on the same network, and let your password manager save the token. `nogt url` prints it again whenever you need it; it never appears in a log.

- **Why `curl`:** the builds aren't signed by Apple yet. macOS blocks an unsigned file a browser downloaded; `curl` doesn't mark it that way.
- **Or build from source** (Go 1.27 or later): `git clone https://github.com/ncuria/nogt && cd nogt && go build -o ~/.nogt/bin/nogt .`

- **Start it from Terminal.app.** The driver types into tabs using Terminal's own Automation permission. A process started any other way, such as launchd or SSH, triggers a new permission prompt, and that can't be answered from a phone.
- The first time, macOS may ask whether Terminal may control Terminal. Allow it.
- **Start it at login:** put the command in a file Terminal opens, and add that file to System Settings → General → Login Items (in the file picker, Cmd+Shift+. shows the hidden `~/.nogt`):
  ```sh
  # on the hub:
  printf '#!/bin/sh\nnohup ~/.nogt/bin/nogt run >/dev/null 2>&1 &\n' > ~/.nogt/start-nogt.command && chmod +x ~/.nogt/start-nogt.command
  # on a machine that joined a hub:
  printf '#!/bin/sh\nnohup ~/.nogt/bin/nogt run --join >/dev/null 2>&1 &\n' > ~/.nogt/start-nogt.command && chmod +x ~/.nogt/start-nogt.command
  ```
  At login a Terminal window opens and starts nogt with Terminal's permission; it can be closed. If nogt is already running, the second one just exits.

**Optional, improved status tracking:** `~/.nogt/bin/nogt hook --install` adds nogt's hooks to Claude Code's settings, and, on macOS and Linux, to Codex's `~/.codex/hooks.json` if Codex is installed. Codex runs them only once you've trusted them in its `/hooks` screen.
- **Where:** `~/.claude/settings.json`, or in the folder `CLAUDE_CONFIG_DIR` names, if you set one. A settings file that's a link (into a dotfiles folder, say) is changed where it lives, and its backup goes there too.
- **What's kept:** your other settings and hooks, including ones that share a group with nogt's. A backup comes first: `settings.json.bak-nogt-<time>-<n>`, next to your settings; delete it once you're happy.
- **What changes:** the file is rewritten in its own layout (key order and indentation may change); its permissions stay as they were. Your settings themselves are unchanged.
- **Undo:** `--uninstall` removes nogt's hooks and nothing else.

## More machines
The Mac you started on is your **hub**: it serves the page and gathers the others. Every other machine joins it.
1. On a device that's already logged in (your phone, say), open the hub's **Machines** page (the monitor icon), name the new machine, choose its platform, and press **Create join code** (it asks you to confirm it's you first).
2. On the new machine, open the short **setup link** the page shows (like `http://<hub>:7420/s/7kq9f-m2pxw`) in its browser, and run the commands it lists. The setup link works once, for 30 minutes, and needs no login. The commands download nogt with a one-time link, check its SHA-256, and join. In short, on a Mac (in Terminal.app):
   ```sh
   curl -fsSLo nogt '<one-time link>' && echo '<sha256>  nogt' | shasum -a 256 -c - \
     && chmod +x nogt && mkdir -p ~/.nogt/bin && mv nogt ~/.nogt/bin/nogt              # download, check, put in place
   ~/.nogt/bin/nogt join https://<hub>:7420 <join-code>   # once: saves ~/.nogt/join.json, then stays connected
   nohup ~/.nogt/bin/nogt run --join >/dev/null 2>&1 &   # then keep it connected in the background
   ```
   On Windows (in PowerShell):
   ```powershell
   Invoke-WebRequest -UseBasicParsing -OutFile nogt.exe '<one-time link>'; if ((Get-FileHash nogt.exe).Hash -ne '<SHA256>') {
     Remove-Item nogt.exe; throw 'the download did not match' }   # download and check
   .\nogt.exe join https://<hub>:7420 <join-code>   # once: saves the join, then stays connected
   .\nogt.exe install                               # then run in the background at every logon (no admin)
   ```
   The new machine never opens the hub's page or logs in, so the hub's web token stays off it.
- **Machines talk to the hub over TLS only.** The hub has its own key, and the join code carries its fingerprint, so the machine knows it reached your hub and not something pretending to be it. A hub with a real certificate (or behind a TLS proxy) is checked the usual way instead.
- **A join code lets that one machine connect as itself, nothing more:** it can't open the page or see other machines.
- **To remove a machine** (a lost laptop, say), press the trash icon on its card on the Machines page, or run `nogt machine remove <name>` on the hub. It's cut off at once and can't connect again until it's given a new code. `nogt machine list` shows them all.
- **A join code nobody uses within 24 hours stops working,** so one you made and forgot doesn't stay valid. Once a machine has used its code, it keeps working until that machine is removed. The hub keeps only a hash of each code.
- **A machine trusts only the hub it joined.** Only `nogt join`, run on the machine itself, sets which hub that is; nothing the hub sends can change it. To move machines to another hub, or after changing how the hub proves itself (a real certificate, a proxy, a lost key), join each machine again.
- **To join a machine again** (its setup was lost, or you moved it to another hub), make a new code for its name. If it's connected, the page warns first, since the new code disconnects it. For a machine that's already set up, the page shows one command to run there, `nogt join` with the new code: it saves the code, and the nogt running there switches to it within a few seconds.
- `nogt machine add <name>`, on the hub, prints the join command without the page. For a machine that has already joined, add `--replace`.

## Reaching it from anywhere
Use a private overlay network (Tailscale, WireGuard or Twingate), not port forwarding. For HTTPS, which is needed for a home-screen app, secure cookies and passkeys (added in **Settings**, to log in without the token):
- **Run the hub behind a reverse proxy.** The container image is made for this:
  ```sh
  docker compose up -d && docker compose exec nogt /nogt url      # hub only; how to log in
  ```
  It runs `nogt serve --driver none --behind-proxy`, which can't know the address your proxy gives it, so `nogt url` prints the token to add to that address (`https://<your address>/?t=<token>`); add `--name <your address>` to the command and it prints the whole link. Point Caddy, nginx or Traefik at port 7420, and keep `/data` on a volume. Publish the port to the proxy only, as `compose.yaml` does: `--behind-proxy` believes the forwarded headers of whoever reaches it, so a plain `docker run -p 7420:7420` would let anyone on the network claim any address. The image carries the release builds for every platform; mount a folder over `/dist` to ship newer ones without rebuilding the image.
- **Or let nogt serve HTTPS itself** with a certificate in a folder:
  ```sh
  nogt run --port 8443 --tls-dir <folder> --name nogt.example.net
  ```
  - acme.sh's `fullchain.cer` plus `<name>.key` and `tailscale cert`'s `<name>.crt` plus `<name>.key` both work.
  - A Let's Encrypt certificate from a DNS-01 challenge works for a machine that isn't reachable from the internet: only a TXT record has to be public.
  - macOS lets a normal user bind port 443 only on all interfaces, so use a high port.
  - With a certificate, plain HTTP on that port only redirects to HTTPS, and the hub tells browsers to use HTTPS for that name for a day (HSTS covers every port on the name).

## Updates
`scripts/dist.sh [version]` builds every platform into the hub's `~/.nogt/dist` and writes a manifest; release tags do the same in CI. The hub's **Machines** page (the monitor icon on the main page) lists every machine with its version and an **Update** button. Pressing it:
1. the hub sends that machine a one-time download link;
2. the machine checks the SHA-256 and swaps its binary;
3. its supervisor restarts it on the new version.

**Update all** does every machine that's behind, with the hub last. A hub that runs from a container image is updated the container way instead: pull or build a new image and restart it (`docker compose pull && docker compose up -d`). Release tags publish the image as `ghcr.io/ncuria/nogt`.

`scripts/deploy.sh` updates your own fleet from your desk (a release is the tag workflow's job): it builds, copies the builds to the hub (`NOGT_DEPLOY_DIST`, an scp target), and presses Update all (`NOGT_DEPLOY_HUB`; add `NOGT_DEPLOY_PIN` for a hub that uses its own key). Put them in `~/.nogt/deploy.env`.

## Commands
| Command | What it does |
|---|---|
| `nogt run [--join] [serve flags]` | keep `nogt serve` running: restarts it, health-checks it, follows its LAN address, renews certificates with `--acme-home`, and becomes a new build itself once that build has proven healthy (it rolls back one that isn't) |
| `nogt serve [flags]` | the web UI and API; a hub for the machines that join it |
| `nogt join <hub> <join-code>` | join a hub; on a machine already running nogt, switch it to a new code |
| `nogt install` / `uninstall` | Windows: stay connected in the background (a per-user scheduled task) |
| `nogt hook --install` / `--uninstall` / `--print-config` | Claude Code and Codex hooks for improved status tracking |
| `nogt doctor` | check this machine's driver and hooks, step by step |
| `nogt url` | the login link for this machine's page (it holds the token) |
| `nogt machine add <name> [--replace]` / `list` / `remove <name>` | on the hub: the join command for a new machine (or a new code for one); the machines; revoke one |
| `nogt health` | exit 0 if this machine's server answers (the container's health check) |

Useful `serve` flags: `--driver none` (hub only), `--behind-proxy`, `--tls-dir` / `--name`, `--machine`, `--allow-sleep`.

## Platforms
| Platform | Driver | How it types | Status |
|---|---|---|---|
| macOS, Terminal.app | `terminal-app` (JXA) | Terminal's `do script … in tab`. Works locked, no focus. Every key is followed by Return. | daily use |
| Windows, PowerShell (console or Windows Terminal) | `windows-console` (PowerShell + inline C#) | console input events through `AttachConsole`. Works disconnected, no focus. | limited testing |

Codex sessions are found on macOS (Terminal.app) for now; on Windows, Claude Code's.

Drivers are separate programs speaking a small JSON contract, so a new terminal or platform never touches the core.

**Not supported (yet):** iTerm2, Ghostty, VS Code's terminal, and Linux terminals. A Linux machine can be a hub without terminals of its own (the container, or `nogt serve`, which uses no driver on Linux). A `tmux` driver for Linux and WSL is planned (`docs/design.md`, "Next").

## Alternatives
- **[Claude Code Remote Control](https://code.claude.com/docs/en/remote-control)** (`/remote-control`) is built in (as of November 2026): you continue a session from the Claude app or claude.ai/code. It connects through Anthropic's servers, and you turn it on per session or in your settings. nogt stays on your own network and sees every Claude session in Terminal.app, PowerShell or Windows Terminal on all your machines, with nothing to turn on.
- **tmux with ssh or mosh** over an overlay network needs no new software, can type into anything, and works on Linux. What nogt adds is one screen showing which sessions need you, and push alerts.
- **Session managers and mobile clients** (such as Happy, Claude Squad or Agent of Empires) do more, but you start your agents through them, often with a wrapper, tmux, worktrees or a relay. nogt only attaches to the terminals you already use.

## Security
Anyone holding a machine's web token can type into its sessions, so **treat the token as a password**:
- keep nogt on your LAN or an overlay network;
- use HTTPS for anything that leaves the LAN.

Sensitive actions, such as removing a machine, ask you to confirm it's you first, good for 5 minutes (**Settings**, on by default), so a lost or borrowed phone that's still logged in can't do them unasked. On a hub reached at a name over HTTPS, you can add **passkeys** in Settings, to log in and confirm with Face ID, a fingerprint or a security key; the token always works too.

The details, including what each credential can do, are in [SECURITY.md](SECURITY.md).

## What's in `~/.nogt`
| File | What it is |
|---|---|
| `web-token` | the password for this machine's page |
| `join.json` | on a machine: its hub's address, fingerprint and join code |
| `join.lock`, `join-running.json` | on a machine: held while nogt runs joined, saying whether it's supervised, so `nogt join` hands a new code to it |
| `hub.json`, `join-tokens.json`, `tls/self.key` | on the hub: how machines reach it, a hash of each join code, and its TLS key |
| `push.json`, `vapid.pem` | on the hub: devices with notifications on, and the key that signs them |
| `settings.json`, `passkeys.json` | on the hub: the Settings page's options, and the public keys of your passkeys |
| `nogt.db` | hook events from Claude Code and Codex (last 7 days), when the hooks are installed |
| `web.log`, `nogt.log` | logs (capped at 10 MB, with one older copy); they never hold the token |
| `nogt-run-*.pid`, `start-nogt.command` | `nogt run`'s process ID, and the launcher from "Start it at login" if you made one |
| `bin/`, `dist/`, `drivers/` | the program, builds for other machines, and the unpacked drivers |

## Uninstall
- **macOS:** stop `nogt run`, run `~/.nogt/bin/nogt hook --uninstall` if you added the hooks, then `rm -rf ~/.nogt`.
- **Windows:** `& "$env:LOCALAPPDATA\Programs\nogt\nogt.exe" uninstall` (it removes the background task and nogt's hooks), then delete `%LOCALAPPDATA%\Programs\nogt` and `%USERPROFILE%\.nogt`.
- **On the hub,** press the trash icon on the machine's card on the Machines page (or run `nogt machine remove <name>`).

## Development
```sh
scripts/check.sh      # gofmt, notices, vet for macOS/Linux/Windows, tests with the race detector (about 50 s), staticcheck
```
The tests need nothing beyond Go: the test binary plays the terminal driver. Read [CONTRIBUTING.md](CONTRIBUTING.md) for how to contribute, and [docs/design.md](docs/design.md) for how it fits together.

**Layout:**
- `*.go`: the core;
- `internal/driver`: running drivers and their contract;
- `internal/fleet`: the hub–machine protocol and the session record;
- `ui/`: the web page;
- `drivers/`: platform drivers;
- `scripts/`: build and checks;
- `docs/`: the design.

## License
[MIT](LICENSE) © 2026 Nick Curia

nogt is an independent project, not affiliated with or endorsed by Anthropic.
