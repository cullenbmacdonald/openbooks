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
- **`discord/pool.go`** — `Pool`: gives **every search and every download its
  own short-lived `core.IrcClient`** and exposes a synchronous
  `Search` / `Download` API with timeouts, rate limiting, and progress logging.

## Why a connection per request

The bot used to share **one** long-lived IRC connection between all Discord
users (a `Broker` serialized requests over it). That had two problems: only one
search or download could run at a time, so a second user's request queued and
often timed out; and when that one connection went bad while still looking alive,
the bot broke for everyone until the service was restarted.

Now each request works like a browser tab on the web server:

1. `Pool.open` takes a free **slot** (at most `MaxConnections`, default 3,
   `--discord-connections`). If none is free the caller waits, and the user sees
   a "busy, starting shortly" message.
2. It connects as `<name><slot>` (e.g. `me1`, `me2`) so concurrent
   connections never collide on a nick, and waits until the server's NAMES list
   for `#ebooks` arrives (the join is confirmed) — up to `joinTimeout` (60s).
3. The search or download runs with that connection's own `core.Handlers`, so
   replies need no correlation: whatever arrives on the connection belongs to
   the one request.
4. The connection is closed (reader context cancelled first, so core's
   auto-reconnect doesn't kick in) and the slot freed.

A search and the later download are separate connections: the user can take
minutes to pick a book, and holding a connection open meanwhile would block
others. Other behavior:

- The search rate limit (`RateLimit`) is enforced across all connections.
- A search the search bot never acknowledges (`has been accepted`) within
  `searchAckTimeout` (2m) fails with `ErrNoAck` instead of waiting out the full
  8-minute search timeout.
- If a connection drops mid-request, the request fails immediately with
  `ErrConnectionLost`; the next request gets a fresh connection.
- If an op kicks the connection, the request fails immediately with `ErrKicked`
  (core does not rejoin after a kick).

**Don't put "bot" in the nick.** In Dec 2026 a `#ebooks` op started kicking
clients that look automated, with the reason `bot`. Our `<name>-bot` nick got
kicked, along with `openbooks`, `openbooks-user`, `ZakkuBot` and others, while
the web server's plain `<name>` nick was left alone. Short-lived connections with
ordinary nicks are the best defence; auto-rejoining after a kick invites a ban.

Keep `MaxConnections` small: IRC networks limit connections per host, and the
web server's per-browser connections count too.

## Isolation from the web server

`server.startDiscordBot` builds a `discord.Config` from the server config and
launches `discord.Run` in a goroutine bound to the server's context. That
goroutine supervises the bot: if `Run` fails (e.g. IRC or Discord was
unreachable at startup) it is retried with backoff (10s → 5m) rather than
leaving the web server up and the bot dead until a restart. The bot's
connections use **distinct IRC nicks** (`<name>1`, `<name>2`, …) so they
don't collide with each other or with the web server's per-browser connections. It shares the same download directory,
search rate limit, `--log`, and `--debug` settings.

## Configuration

Enabled when **both** a token and a guild id are present:

| Flag | Env | Notes |
|------|-----|-------|
| `--discord-token` | `DISCORD_TOKEN` | Bot token (Developer Portal → your app → Bot → Reset Token) |
| `--discord-guild` | — | Guild (server) id; registers the command instantly in that guild |
| `--discord-connections` | — | Max IRC connections at once (default 3) — i.e. how many searches/downloads run in parallel |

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
