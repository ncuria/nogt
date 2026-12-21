# Changelog

All notable changes, newest first. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/).

## 0.3.1 (2026-12-21)

### Fixed
- **Windows: guided answers stopped at the last step,** reporting empty answers, because a Windows console shows the summary before Submit differently. nogt now reads it there and submits.
- **A question from Claude showed as idle or running,** not waiting on you: a single question (its hook says only that a tool started), or any question when there was no hook event for it. With Claude's question prompt on screen, on macOS or Windows, the session now waits on you.

## 0.3.0 (2026-12-20)

### Added
- **Codex sessions,** beside Claude Code's: nogt finds them in Terminal on macOS, labels every session Claude or Codex (with Claude and Codex filters when both are running), and gets their status from Codex's hooks, which `nogt hook --install` now sets up too (Codex runs them once you trust them in its `/hooks`). `nogt doctor` shows whether each agent's hooks are installed.
- **Answering Claude's multiple-choice questions from the phone.** When Claude asks several at once, **Answer** opens them as a form, with each option's description and a field for your own answer. nogt types the answers into Claude's prompt, checking the screen as it goes, and submits once the prompt's own summary matches; **Cancel questions** declines them. The terminal shows the prompt as usual meanwhile. Needs the hooks.
- **Answering Claude's questions without the terminal prompt,** on macOS and Linux: when your last message to that session came through nogt, or it's open on your phone as Claude asks, its hook holds the questions for your answers (for up to two minutes) and passes them straight to Claude. The terminal says so, and any key there brings the prompt back to the desk. Run `nogt hook --install` again to add this hook.
- **Keys 4 and 5,** for prompts with more options.

### Changed
- **Clear** for the session list's filters is always in view, beside the chips rather than after them.

### Fixed
- **Windows: guided answers** didn't appear, because Claude's prompt is drawn with plain marks in a Windows console (`>`, `√`, `[ ]`). nogt now reads it there too.
- **macOS: number keys in Claude's multi-question prompts** answered two questions at once: the number chose its option and moved on, and the Return Terminal adds answered the next one. A number now chooses its option without that.

## 0.2.1 (2026-12-08)

### Changed
- **When Terminal stops responding,** nogt pauses its requests to it, waiting 30 seconds and then longer, up to 5 minutes, instead of trying again every 40 seconds, and says so in its log. Slow answers from Terminal are logged too.

## 0.2.0 (2026-12-06)

### Added
- **Step-up for sensitive actions.** Adding or removing a machine, adding or removing a passkey, and turning this protection off ask you to confirm it's you first, with a passkey or your login token, good for 5 minutes. It's on by default, on a new Settings page. The prompt and the login page name the hub, so a password manager keeps each hub's token apart.
- **Passkeys,** on a hub reached at a name over HTTPS: log in, and confirm a step-up, with Face ID, a fingerprint or a security key. Add and remove them in Settings; your first can be added without confirming, right after you log in. The token keeps working, and is the way back in if you lose them.
- **Files can show what git ignores.** Turn on **Ignored** to list it too, such as notes or a plan Claude wrote outside git, or a `.env`. Opening one of those files asks you to confirm it's you, and its contents blur after a minute alone or when you switch apps, with a Show button over them. A folder git ignores whole, such as `node_modules`, is read only when you open it. In a folder without git, Ignored lists the folder itself.
- **Rejoining a machine is one command.** Making a new code for a machine that has already joined asks first, since it disconnects that machine, then shows the one command to run there. `nogt join` on a machine where nogt is already running hands it the new code, rather than starting a second copy. On the hub, `nogt machine add` needs `--replace` for such a machine.

### Changed
- **Files browses a folder at a time.** A path at the top goes back up; what changed in and below the folder is at the top, and foldable; each folder shows its file count and how many of its files changed. Going back up, or back from a file, returns to where you were.
- **Find searches the folder you're in** and everything below it (from the top, the whole repository), and an × clears it.
- **Making a join code** shows what it's for in place of the form, with **Add another machine** to start over, so a second click can't make a duplicate; errors show beside the form.

### Fixed
- **Files opened part-way down, or at the bottom,** keeping its place from earlier or from another session. It now starts at its top.

## 0.1.1 (2026-12-04)

### Fixed
- **macOS: finished Terminal tabs.** A tab whose process had ended ("[Process completed]") keeps its old tty, which macOS gives to the next new tab. nogt could take that dead tab for the new tab's Claude session: the session was listed more than once, its screen could read as closed while Claude was still running, and keys sent to it could go to the dead tab. Finished tabs are now skipped.

### Changed
- `golang.org/x/sys` 0.50.0.

## 0.1.0 (2026-12-02)

The first public release ([v0.1.0](https://github.com/ncuria/nogt/releases/tag/v0.1.0)).

### Added
- **Sessions:** every Claude Code session in Terminal.app (macOS) or PowerShell and Windows Terminal (Windows), on every machine, in one list, grouped by status, machine, parent folder or recent activity, with "needs you" first.
- **A session view:** the live screen with scrollback, a message box, and the keys Claude asks for.
- **Files:** the session's git repository, read-only, with what has changed first. Only files git tracks or would add are shown.
- **Status:** read from the screen, or more accurately from optional Claude Code hooks (`nogt hook --install`).
- **Notifications:** web push to a phone or browser when a session needs you (needs HTTPS).
- **A fleet:** one hub; every other machine joins it by connecting out over TLS, so it needs no open port. Join with a code (or a single-use setup link), pinned to the hub's key. A join code nobody uses within 24 hours stops working, and a lost machine can be removed from your phone, which cuts it off at once.
- **Updates:** the hub ships checked builds to its machines; a build that doesn't prove healthy (it crashes, hangs or never gets going) is rolled back by itself. A container hub is updated by pulling a new image.

### Known limitations
- **Windows:** limited testing.
- **Linux:** no terminal driver yet. A Linux machine can be a hub (the container, or `nogt serve`), without sessions of its own.
- **Not supported yet:** iTerm2, Ghostty, VS Code's terminal, tmux.
- **macOS:** Terminal adds Return to everything typed, so `Tab`, `→` and `←` are each followed by Return, and Up/Down aren't offered.
- **Self-update** needs something to restart nogt: `nogt run`, or the Windows background task (`nogt install`).
- **Meant for your own network** (a LAN, or an overlay such as Tailscale or WireGuard), not the open internet. See [SECURITY.md](SECURITY.md).
