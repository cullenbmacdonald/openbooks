# CLAUDE.md

Orientation for coding agents working in this repo. Keep it accurate — update it
when the architecture changes.

OpenBooks is a single-purpose IRC client that searches for and downloads eBooks
from IRC Highway's `#ebooks` channel. It exposes the same core over multiple
**interfaces**: a terminal CLI, a web server (React frontend), a desktop webview,
and a Discord bot.

## Golden rule

There is **one** implementation of "connect to IRC, search, download, parse":
`core.IrcClient` (`core/client.go`). Every interface is a thin wrapper that calls
it and supplies a `core.Handlers` callback struct. **Do not** reimplement IRC,
DCC, or search-result parsing inside a UI — wire up `core.IrcClient` instead.
See [Adding an Interface](docs/docs/developers/adding-an-interface.md).

## Layout

| Path | Role |
|------|------|
| `irc/` | Low-level IRC connection (`irc.Conn`) |
| `dcc/` | DCC file-transfer protocol (how files actually arrive) |
| `core/` | Shared orchestration: `IrcClient`, `Handlers`, search/download, parsers |
| `cli/` | Terminal interface (wraps `core.IrcClient`) |
| `server/` | Web server: chi router, websockets, embedded React app (`//go:embed app/dist`) |
| `discord/` | Discord bot: `Run` + `Link` (one on-demand IRC connection that leaves when idle) |
| `desktop/` | Native webview over the web server |
| `cmd/openbooks/` | Cobra entrypoint (default desktop; `server` / `cli` subcommands) |
| `cmd/mock_server/`, `mock/` | Mock IRC + DCC servers for local dev/tests |

## Build / run / test

This repo uses [go-task](https://taskfile.dev) (`Taskfile.yaml`), not Make.

```bash
task dev:mock      # run mock IRC+DCC server on localhost:6667
task dev:server    # build + run web server against the mock
task dev:cli       # build + run CLI against the mock
task dev:client    # run the React frontend in dev mode (server/app)
task dev:desktop   # experimental webview mode

go test ./...      # tests
./build.sh         # build React app + cross-platform binaries into build/
```

### Frontend embed gotcha (read this before `go build`)

`server/` does `//go:embed app/dist`. On a fresh checkout that directory does
**not** exist, so **any** build pulling in `server` or `desktop` (including
`go build ./...` and `cmd/openbooks`) fails with:

```
server/routes.go: pattern app/dist: no matching files found
```

Fix it one of two ways:

- Real build: `cd server/app && npm install && npm run build` (or `./build.sh`).
- Go-only compile check (no frontend needed):
  `mkdir -p server/app/dist && touch server/app/dist/index.html`
  then build/vet, then `rm -rf server/app/dist`.

The `core`, `irc`, `dcc`, `cli`, and `discord` packages build standalone without
the frontend (e.g. `go build ./discord/`).

### Known pre-existing test failure

`core/search_parser_test.go` fails on `master` (`Expected 57 results but got 40`)
— a parser-vs-testdata mismatch unrelated to current work. Don't be alarmed and
don't "fix" it unless that's the task.

## Releasing

Tags are lightweight and look like `vX.Y.Z-cbm` (this fork's suffix). Pushing a
tag that matches `v*.*.*` runs `.github/workflows/release.yml`, which builds all
platforms and creates a **draft** release named `Release refs/tags/<tag>`.
Publishing is a manual step.

```bash
git checkout master && git pull
git tag vX.Y.Z-cbm && git push origin vX.Y.Z-cbm
gh run watch "$(gh run list --workflow release.yml -L 1 --json databaseId -q '.[0].databaseId')" --exit-status
gh release edit vX.Y.Z-cbm --draft=false --latest --title vX.Y.Z-cbm --notes "..."
```

Bump minor for new or changed flags or behaviour, and patch for fixes. Link the PR(s) in
the notes.

## Deploying to the home server

The production instance (web UI + Discord bot) runs on a home server:

- **Host:** `ssh -i ~/.ssh/proxmox_root cullen@192.168.1.230`. `cullen` has
  sudo with a password; **ask the user for it**. Never write it into the repo,
  which is public. For non-interactive use: `echo "$PW" | sudo -S -p "" <cmd>`.
- **Service:** systemd unit `openbooks.service`, running as user `docker`.
  `ExecStart=/home/docker/openbooks_linux server --log --debug -d /mnt/media/downloads -n gerrystiene --persist --no-browser-downloads --discord-guild …`.
  The Discord token is in the unit's `Environment=DISCORD_TOKEN=…`; don't print
  or copy it.
- **Logs:** `sudo journalctl -u openbooks` holds app output (Discord search sent or
  acknowledged, errors). Raw IRC traffic goes to `/mnt/media/downloads/logs/<nick>--<timestamp>.log`.
  The web side logs as `gerrystiene--…` and the Discord bot as `ianedwards--…`.
- **The server has no `curl`.** Download the release asset locally and `scp` it.
  An earlier "deploy" silently restarted the old binary because the download had
  failed.

Install a release (from your machine):

```bash
D=$(mktemp -d)
gh release download vX.Y.Z-cbm -R cullenbmacdonald/openbooks -p openbooks_linux -D "$D"
shasum -a 256 "$D/openbooks_linux"          # compare with the release asset digest
scp -i ~/.ssh/proxmox_root "$D/openbooks_linux" cullen@192.168.1.230:/tmp/openbooks_linux
ssh -t -i ~/.ssh/proxmox_root cullen@192.168.1.230 'sudo sh -c "systemctl stop openbooks \
  && install -o docker -m 755 /tmp/openbooks_linux /home/docker/openbooks_linux \
  && sha256sum /home/docker/openbooks_linux && systemctl start openbooks" && rm /tmp/openbooks_linux'
rm -rf "$D"
```

Then **verify it's the new build**. Don't assume:

- `systemctl show openbooks -p ExecMainStartTimestamp` should show the time you just restarted.
- `/home/docker/openbooks_linux server --help | grep discord-nick` should show the
  current flags.
- The journal line `Discord: connects to … as <nick> on demand` should be there.
  The bot doesn't touch IRC until a `/request-book` comes in, so a new
  `gerrystiene-bot--…` IRC log appearing at startup means an old binary is running.
- Run a real `/request-book` and watch the journal for `sent search` followed
  by results, not `never acknowledged`.

## Things that will bite you

- **IRC etiquette is load-bearing.** Searches are rate-limited (≥10s) and IRC
  Highway **allow-lists client versions** via CTCP VERSION. `ircVersion` in
  `cmd/openbooks/main.go` must stay on their allow-list or connections are
  blocked. See [IRC & DCC](docs/docs/developers/irc-and-dcc.md).
- **DCC transfers can stall.** `dcc/dcc.go` has a dial timeout + per-read idle
  deadline so a stalled sender fails instead of hanging with a `.temp` file.
- **The Discord bot must look like one person, not a bot.** #ebooks ops kick
  bot-looking clients and host-ban ones that come back, which would also take
  down the web UI. So `discord.Link` uses **one** ordinary nick
  (`--discord-nick`, never containing "bot"), connects on demand, waits 20s
  after joining before speaking (@Search silently ignores instant searches),
  leaves after 20m idle, runs one request at a time, and stays off IRC for 30m
  after a kick.
  Don't add nick rotation, parallel connections, or 24/7 idling without reading
  [Discord Bot](docs/docs/developers/discord-bot.md). A failed request discards
  its connection; close one by cancelling its reader context *before*
  `Disconnect`, or core's auto-reconnect revives it. The core stack also self-heals long-lived connections (web/CLI): an
  idle-read watchdog in `irc.Conn`, (re)JOIN on `001`/`404`/`442`, and nick
  fallback on `433`. It deliberately does **not** rejoin after a `KICK`.
- **Don't commit `server/app/package-lock.json` churn.** npm rewrites it with
  `"peer": true` noise; keep it out of unrelated commits.

## Deeper docs

These live in the mkdocs **Developers** section (`docs/docs/developers/`):

- [Architecture](docs/docs/developers/architecture.md) — packages, layering, data flow
- [IRC & DCC](docs/docs/developers/irc-and-dcc.md) — the IRC/DCC search+download protocol
- [Adding an Interface](docs/docs/developers/adding-an-interface.md) — build a new UI on `core.IrcClient`
- [Discord Bot](docs/docs/developers/discord-bot.md) — Discord bot design + config
- [Local Development](docs/docs/developers/development.md) — local dev, mock servers, workflows
