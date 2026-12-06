# Security

nogt is a remote control for your terminals. **Anyone who can use a machine's nogt can type into its Claude sessions, so they can run commands as you on that machine.** Everything below follows from that.

## Credentials
| Credential | Where it lives | What it allows |
|---|---|---|
| **Web token** | `~/.nogt/web-token` (mode 600). A browser holds it as an HttpOnly cookie. | Full use of that machine's nogt: read screens and send input. On the hub, that covers every machine in the fleet. |
| **Join code** | the machine's `~/.nogt/join.json`. The hub keeps only its SHA-256, in `join-tokens.json`. | Lets that one machine connect and act as itself. No UI access, and no say over other machines. Whoever holds it can pose as that machine: they receive what you type to it and can show you made-up screens. A code nobody uses within 24 hours stops working. Revoke one with the trash icon on its card on the Machines page (or `nogt machine remove`): the machine is cut off at once. |
| **Hub TLS key** | the hub's `~/.nogt/tls/self.key` (mode 600) | Proves the hub to its machines: its fingerprint is part of every join code. Whoever holds it could pose as the hub to machines that trust that fingerprint. |
| **One-time download link** | in memory on the hub, single use: 5 minutes for an update, 30 minutes for a new machine | Fetches one build file. A new machine gets its build this way, so it never needs the web token. |
| **Setup link** (`/s/<code>`) | in memory on the hub, single use, 30 minutes | Shows the new machine its commands, including its join code and download link. Lookups are rate-limited; the code is about 50 bits. |

## What nogt does for you
- **Listening:** it binds one address and refuses `0.0.0.0`, unless you pass `--allow-all-interfaces`, which is meant for containers, where the port mapping decides exposure.
- **New machines never log in.** The join code, a one-time download link and a one-time setup link are made on a device that's already logged in; the new machine only opens the setup link and runs the commands, so the web token never lands on it.
- **One copy per join code.** If two running copies of nogt share a join code, the one that finds itself replaced backs off and says so in its log, and the Machines page shows the machine as "connected from two places".
- **A machine trusts only the hub it joined.** Its `join.json` is written only by `nogt join` on that machine; nothing the hub sends can point it at another hub or another key.
- **Machines talk to the hub over TLS only, and check who they reached.** A machine connects out to its hub; the hub refuses machine requests that didn't arrive over TLS. The machine checks the hub's key against the fingerprint in its join code, or, for a hub with a real certificate or behind a TLS proxy, checks the certificate the usual way. Machines and hub also check that they speak the same protocol version.
- **Login:** rate-limited to 10 attempts a minute from each address, with no overall cap (one would let anyone who can reach the port lock everyone out), and checked in constant time. nogt refuses to start with a token shorter than 20 characters, so an empty or truncated token file never means "no password". The cookie is HttpOnly and SameSite=Lax, and Secure over HTTPS, including behind a proxy with `--behind-proxy`.
- **Sensitive actions ask again (step-up):** removing a machine, adding a machine once the hub has one, and turning this protection off each need your login token entered again, good for 5 minutes. The hub checks it on every such request, through a cookie it signs with a key derived from the token; the page only asks. Attempts share the login's rate limit and are logged. It's on by default, on the Settings page. It guards against a lost or borrowed phone, or a glance over the shoulder, not against whoever knows the token.
- **Pages can only run their own scripts:** every page is sent with a Content-Security-Policy that allows only its own inline scripts (by hash) and nothing from elsewhere, and can't be framed. Data from other machines is shown as text, never as HTML.
- **Cross-site requests are refused:** a request whose Origin doesn't match is rejected, and the API accepts only JSON.
- **Input goes only to live Claude sessions:** an ID must belong to a session the driver currently reports. Terminal IDs get reused, so the page also sends the pid of the Claude it's showing, and the machine refuses the input if a different Claude now runs in that terminal. Links to a session (from the list or a notification) carry that pid too.
- **Sent text stays text:** control characters other than line breaks and tabs are dropped, so pasted text can't end the bracketed paste early and run the rest as keystrokes. Keys have their own list.
- **Keys come from each driver's own list,** and a second Esc within 2 seconds is refused, because Esc Esc opens Claude's rewind menu.
- **Updates are checked:** a machine downloads a new build from its hub, over the same checked TLS, and installs it only if its SHA-256 matches. That protects the download, not where the build came from: **whoever controls the hub, or holds its web token, can send a build that every machine will install.** Builds aren't signed yet.
- **Notifications reveal little:** a push says only "<machine> · <folder>" and "needs approval" or "is waiting for you" and links to the session. It's encrypted end to end (RFC 8291), so the vendor's push service (Apple, Google, Mozilla) carries it without being able to read it. This is the one way data leaves your network, and only for devices where you turned notifications on.
- **Files are read-only and narrow:** the Files view serves only paths git lists for the session's repository: files it tracks, and untracked files it doesn't ignore. Ignored files (such as `.env`), anything outside the repository and arbitrary paths are refused, and symbolic links are shown as links, never followed out of the repository. Each file or diff viewed is logged on the machine that owns the session. A file can still show a secret that was written into a tracked file. Git runs with the repository's fsmonitor, textconv, external-diff and filter programs switched off. Filters from your own global config (Git LFS, say) still run, as they do whenever you use git.
- **Hooks can't break Claude:** `nogt hook` never prints to stdout and always exits 0.

## Limits to know about
- **The login link carries the token.** `https://<hub>/?t=<token>` logs you in once, but the full URL can end up in browser history and in a reverse proxy's access log. Log in from the form (a password manager can fill it in), or keep those logs private.
- **One token for every device.** The cookie holds the web token itself, so you can't sign out one lost phone: change the token (delete `~/.nogt/web-token` and restart) and log in again everywhere.
- **The fingerprint is trusted on first use.** A machine learns the hub's fingerprint from the join command you paste. If you opened the Machines page over plain HTTP on a network you don't trust, someone there could have changed that command. On such a network, open the page over HTTPS, or check that the fingerprint matches the `pin` in the hub's `~/.nogt/hub.json`. The download link and the build's SHA-256 come from the same page (or setup link), so they share this limit.
- **Keep the hub's TLS key.** Back up `~/.nogt/tls/self.key`. If it's lost, or the hub switches to a real certificate or a proxy, every machine must join again.
- **Use `--behind-proxy` only when the proxy is the only thing that can reach nogt's port.** With it, nogt believes `X-Forwarded-Proto` and `X-Forwarded-For`, so anyone else who can reach the port could claim HTTPS (getting past "machines must use TLS") or another address (getting past the per-address login limit). The compose file binds to 127.0.0.1 for this reason. With more than one proxy in a row, the address nogt sees is the nearest proxy's, so everyone shares one login limit.
- **Behind a reverse proxy, keep the Host header.** Writes are checked against the request's Origin and Host, so a proxy that rewrites Host makes every write fail with "cross-origin".
- **Supported versions:** the latest release only, best effort.

## What you should do
- **Keep nogt off the public internet.** Reach it over your LAN or an overlay network (Tailscale, WireGuard or Twingate).
  - If you put it behind a public tunnel, put the tunnel's own identity check in front of it: ngrok OAuth, Cloudflare Access, or similar.
  - A tunnel that terminates TLS sees your token and everything you type.
- **Use HTTPS for your browser beyond your LAN.** Browsers may use plain HTTP on port 7420, which is fine only on networks you trust. (Machines always use TLS.) With a real certificate (`--tls-dir`), plain HTTP only redirects to HTTPS, and browsers are told to stay on HTTPS (HSTS).
- **Keep secrets out of the repository and out of chat.** nogt never needs API keys. Use the token files above.
- **Only join machines you're allowed to.** On a company-managed computer, ask first. nogt is a remote-control tool: it starts at logon and lets another machine type into that computer's terminals, through a server the company doesn't run. That is likely to conflict with company policy, and endpoint security may flag it.

## Reporting a vulnerability
Use GitHub's **private vulnerability reporting** on this repository ("Report a vulnerability" under the Security tab). Please don't open public issues for security problems. I aim to reply within a week; nogt is maintained by one person.
