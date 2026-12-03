# Contributing

Thanks for your interest. nogt is deliberately small, and these keep it that way. Before a large change, please open an issue first, so we can agree on the approach before you spend time on it.

## Principles
- **Nothing extra on the machines.** Users install a single binary and nothing else: no runtimes, daemons, containers, databases, wrappers or tmux (except on platforms whose driver is tmux). Drivers use what the platform ships: JXA on macOS, PowerShell on Windows.
- **Stay out of the agent's way.** nogt attaches to the terminals people already use. It never starts, wraps or reconfigures Claude, apart from the optional hooks.
- **Few dependencies.** The core uses the Go standard library plus a pure-Go SQLite. Adding a dependency needs a strong reason, and `scripts/notices.sh` to add its license to `THIRD_PARTY_NOTICES.md` (`check.sh` fails until you do).
- **Finish matters.** A small feature done properly beats a big one done roughly: clear errors, honest UI labels, no surprise restarts.

## Development loop
```sh
scripts/check.sh            # gofmt, notices, vet (darwin/linux/windows), go test -race (about 50 s), staticcheck, Windows test compile
go build -o build/nogt . && build/nogt doctor
```
- **The tests need nothing installed:** `main_test.go` makes the test binary play a fake terminal driver (`internal/driver` has its own smaller one), and the tests run in a temporary home folder of their own, with none of your `NOGT_*` settings or git config.
- **Add a test with each fix.** The status, preview and guard logic is easy to break silently.
- **UI changes:** `ui/` is plain HTML and JavaScript, with no build step. There are no automated tests for the page yet: check a change in a browser, at phone size, in light and dark.

## Adding a platform or terminal
Write a driver: `drivers/nogt-driver-<name>[.ps1]`, implementing the JSON contract in `docs/design.md` §3. The core doesn't change.
- Report honest capabilities: which keys you support, whether you can place text without submitting, and whether input works on a locked or disconnected screen.
- Support `serve` mode. One process per request is too slow on most platforms.

## Pull requests
- Keep them focused. Describe what you measured, not just what you changed: behavior on real terminals is the hard part.
- Add no telemetry, no network calls to third parties (Web Push, which people turn on themselves, is the one exception), and no auto-updates without a person pressing a button.
