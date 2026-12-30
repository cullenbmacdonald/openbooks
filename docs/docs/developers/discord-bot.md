# Discord bot

The Discord bot lets users search for and download eBooks from Discord via a
`/request-book` slash command. It runs **alongside the web server** rather than
as a separate binary.

## User flow

1. User runs `/request-book query:<title/author>`.
2. Bot defers the reply, searches IRC, and renders results as a **select menu**
   (Discord caps menus at 25 options; the bot shows the first 25 and notes the
   total).
3. User picks one. The bot downloads the book to the server's download directory
   **and uploads the file** into the Discord reply. If the upload is rejected
   (too large / missing "Attach Files" permission) it falls back to a message
   with the on-disk path.

Files requested via the **web UI** are never uploaded to Discord — the upload
code lives only in the Discord interaction handler, and the web server uses a
separate IRC connection (see "Isolation" below).

## Package layout

- **`discord/discord.go`** — `Run(ctx, Config)`: opens the Discord session,
  registers the `/request-book` command, dispatches interactions
  (`handleRequest`, `handleSelect`), and cleans up on `ctx` cancel. Holds a
  short-lived in-memory `session` map (keyed by a UUID embedded in the select
  menu's custom id) so a selection can be mapped back to its result set; reaped
  after `sessionTTL`.
- **`discord/link.go`** — `Link`: the bot's single on-demand IRC connection
  (a `core.IrcClient`). Exposes a synchronous `Search` / `Download` API with
  timeouts, rate limiting, kick handling, and progress logging.

## How the bot uses IRC: one person, not a bot

In Dec 2026 a human `#ebooks` op (`fruitloops`) went through the channel kicking
about 25 clients that looked automated, with the reason `bot`. They included our
`<name>-bot`, `openbooks`, `openbooks-user`, `openbooks_mcp`, `ZakkuBot` and
`DCCGrabber_…`. Most had been sitting in the channel for days. Two clients that
rejoined after the kick were kicked again and then **banned by host**
(`MODE +b *!*@<host>`). A host ban on us would take the web UI down too, since
everything comes from the same IP.

So the bot is built to look like one person with an ordinary client open:

1. **One nick, `--discord-nick`** (default `ianedwards`). It must be an
   ordinary name, never anything with "bot" in it, and differ from the web's
   `--name`; if they're the same, `_` is appended. Don't rotate nicks: several
   names from one host looks like clones or ban evasion, and ops ban by host
   anyway.
2. **Connect on demand.** Nothing is opened until a Discord request arrives.
   `Link.dial` connects and waits for the server's NAMES list for `#ebooks`
   (the join is confirmed), up to `joinTimeout` (60s).
3. **Linger, then leave.** A healthy connection stays open for `linger` (20m)
   after the last request, so a search, picking a book and a few more searches
   reuse it. Then we QUIT. We never sit in `#ebooks` for days, and we don't join
   and quit for every request.
4. **Stay quiet for 20s after joining.** `@Search` silently ignores a search
   sent the instant someone joins: no error and no "accepted", just nothing. In
   a Dec 2026 test, the same nick and query got no answer when sent immediately,
   and was accepted in under 2s when sent 20s after joining. So the first
   request on a new connection waits (`core.JoinSettle`, enforced by
   `IrcClient` for every interface) before saying anything in `#ebooks`. A
   reused connection doesn't wait. The web UI hit this too, when a search was
   sent about 2s after the page connected.
5. **One request at a time.** A second request waits (the user sees "busy,
   starting shortly"). Searches are rate limited to `RateLimit` anyway, and a
   second connection from the same host looks like a clone.
6. **No coming back after a kick.** Core doesn't rejoin after a `KICK`. The
   request fails with `ErrKicked`, the connection is closed, and every request
   for `kickCooldown` (30m) fails at once with "try again in N minutes" without
   touching IRC.

### Staying healthy

The old design shared one connection that lived forever. When it went bad while
still answering PINGs, the bot broke for everyone until a restart. Now:

- **Failed requests close the connection.** A timeout, a drop, an
  unacknowledged search or a join failure throws the connection away, and the
  next request dials a fresh one. "No results" and "server offline" are normal
  answers and keep the connection.
- **Drops are never revived by core.** If the link drops while idle, it's closed
  instead of letting core's auto-reconnect revive it. Always cancel the reader
  context *before* `Disconnect`, which is what `conn.close` does.
- **Leftovers are discarded.** Events left from a previous request are drained
  before each new one.
- **Quick failure on no acknowledgement.** A search the search bot never
  acknowledges (`has been accepted`) within `searchAckTimeout` (2m) fails with
  `ErrNoAck` instead of waiting out the full 8-minute search timeout.

## Isolation from the web server

`server.startDiscordBot` builds a `discord.Config` from the server config and
launches `discord.Run` in a goroutine bound to the server's context. That
goroutine supervises the bot: if `Run` fails it is retried with backoff
(10s → 5m) rather than leaving the web server up and the bot dead until a
restart. The bot uses its own nick so it doesn't collide with the web server's
per-browser connections. It shares the same download directory, search rate
limit, `--log`, and `--debug` settings.

## Configuration

Enabled when **both** a token and a guild id are present:

| Flag | Env | Notes |
|------|-----|-------|
| `--discord-token` | `DISCORD_TOKEN` | Bot token (Developer Portal → your app → Bot → Reset Token) |
| `--discord-guild` | — | Guild (server) id; registers the command instantly in that guild |
| `--discord-nick` | — | The bot's IRC nick (default `ianedwards`). An ordinary name, not the same as `--name` |
| `--discord-connections` | — | Deprecated and ignored (the bot uses one connection) |

```bash
openbooks server --name yournick \
  --discord-token <token>   # or export DISCORD_TOKEN \
  --discord-guild <guild-id> \
  --dir /srv/books --persist
```

Both the default desktop mode and `server` mode honor these flags (they're
global; mapped in `cmd/openbooks/util.go`).

Notes:
- The bot only needs the **Guilds** gateway intent (slash commands + components).
  No privileged intents required.
- "Guild" is Discord's API name for a server. With a guild id the command
  appears instantly; registering globally (no guild) can take up to an hour —
  the bot currently registers to the configured guild.
- Discord's slash command names cannot contain spaces/uppercase — keep it
  `request-book`.

## Debugging downloads

Run with `--debug` for concise transfer progress on stdout (`Receiving …`,
percentage, `Transfer complete`). Use `--log` to write the full raw IRC stream to
`<dir>/logs/` (all of the bot's connections share one log file). A download that stalls then fails with `i/o timeout` means the
source bot is flaky — not a bug in the bot. See
[irc-and-dcc.md](irc-and-dcc.md#dcc-transfer-dccdccgo).
