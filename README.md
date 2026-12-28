# seshback

Brings your Claude Code sessions back the way you started them.

- After a reboot, a crash or a closed terminal, every session with Remote Control on returns by itself:
  same conversation, same directory, same flags, same entry on claude.ai/code.
- `seshback resume` lists earlier sessions from all directories and continues one or several.
- You keep starting `claude` as you always did. A small plugin registers the sessions.

seshback is an independent project for users of Claude Code. It is not made or endorsed by Anthropic.

## Requirements

Linux, tmux, Go 1.22+ (to install), Claude Code (tested with 2.1.358), and a systemd user instance or
cron. No root.
On macOS it builds, but automatic restore does not work yet. Native Windows is not supported.

## Install

    GOBIN=~/.local/bin go install github.com/2szabomark/seshback@latest
    seshback enable

`enable` says what it will do and asks first. It installs the plugin, registers the sessions that
already run, and sets up a timer that compares every minute what should run with what does.
`seshback doctor` checks the setup.

## Use

    seshback ls [--all]             list sessions
    seshback resume [text]          pick earlier sessions and continue them
    seshback attach <session>       open a restored session in this terminal
    seshback keep <session>         always bring this one back, remote or not
    seshback stop <session>         end it and do not bring it back
    seshback restore --dry-run      show what the next round would do

Restored sessions run in their own tmux server, so your own tmux is not touched.

### What comes back

| How the session ended | Comes back |
|---|---|
| `/exit`, Ctrl+D or Ctrl+C twice, `seshback stop` | no |
| closed terminal, crash, `kill`, reboot, power loss | yes |

A session that was already running when you installed seshback has no hook yet. It comes back after a
reboot, but not after it ends in another way, because that cannot be told from a normal exit.

## Settings

`~/.config/seshback/config.json`:

| Key | Default | Meaning |
|---|---|---|
| `restore` | `"remote"` | `remote`: Remote Control and kept sessions; `pinned`: kept ones only; `all`; `off` |
| `bypass` | `true` | give back `--dangerously-skip-permissions` to sessions that had it |
| `exclude_cwd` | `[]` | directories to ignore, for example `["/tmp/*"]` |

**With `bypass: true`, a session you started with `--dangerously-skip-permissions` returns without
permission checks while nobody is watching.** Set it to `false` if you do not want that.

## What is stored

`~/.local/state/seshback/registry.json` (mode 0600) holds session ids, directories, names, process ids
and flags from an allowlist. Prompts, inline JSON given to `--settings` or `--mcp-config`, unknown flags
and environment variables are never written. `seshback ls` tells you when a flag was left out.

Restored sessions start through your login shell, so variables you set only by hand in one terminal
are missing. Put them in your shell profile.

## Limits

- `claude remote-control` (server mode) and `claude --bg` sessions are not restored.
- A question at start-up (trust, imports) is never answered for you. `seshback ls` shows
  `needs-attention`; open it with `seshback attach`.
- Five failed starts in a row stop the attempts until `seshback retry`.
- If something else also starts the same session, for example your own systemd unit, turn one of them
  off. The second copy takes Remote Control away from the first.
- Whether a session is remote after `/remote-control` is read from an internal Claude Code file. If a
  future version changes it, use `seshback keep`.

## Uninstall

    seshback uninstall --purge

Removes the timer, the plugin, the registry and the settings. Conversations and running sessions stay.

## Develop

    go vet ./... && go test -race ./...

The tests use a fake `claude` and their own tmux server; they need no login.

MIT licence.
