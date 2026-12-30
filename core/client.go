package core

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/evan-buss/openbooks/dcc"
	"github.com/evan-buss/openbooks/irc"
)

// JoinSettle is how long the client stays quiet in #ebooks after joining.
// @Search silently ignores a search sent right after someone joins (an anti-bot
// rule): in a Dec 2026 test the same nick and query got no answer when sent
// immediately, or 2s after joining, and was accepted within 2s when sent 20s
// after joining. Search and Download wait for it automatically. A variable so
// tests can shorten it.
var JoinSettle = 20 * time.Second

// joinWaitLimit bounds how long Search/Download wait for a join that never
// comes before sending anyway.
const joinWaitLimit = 60 * time.Second

// Handlers contains the callbacks an IrcClient invokes as IRC events are
// processed. Post-processing (DCC download + parsing) is performed before these
// are called, so consumers receive ready-to-use data. Nil callbacks are skipped.
//
// This is the single integration point every OpenBooks interface (CLI, web
// server, Discord bot) implements — the IRC search/download orchestration lives
// here once, and each UI only decides what to do with the results.
type Handlers struct {
	// SearchResults is called after a search results file has been downloaded
	// and parsed. resultsFilePath is the path to the (still on-disk) results
	// file; the consumer owns it and should delete it when done if desired.
	SearchResults func(results []BookDetail, parseErrors []ParseError, resultsFilePath string)

	// BookDownloaded is called with the path to a downloaded book file.
	BookDownloaded func(filePath string)

	// NoResults is called when a search returns nothing.
	NoResults func()

	// BadServer is called when a download targets an unavailable server.
	BadServer func()

	// SearchAccepted is called when a search is accepted into the queue.
	SearchAccepted func()

	// MatchesFound is called with the number of matches the server reported.
	MatchesFound func(count string)

	// ServerList is called whenever the channel user list is (re)parsed.
	ServerList func(servers IrcServers)

	// Message is called with every raw IRC line (intended for logging).
	Message func(line string)

	// Erred is called when downloading or parsing a result/book fails.
	Erred func(err error)

	// Disconnected, if set, is called when the IRC link drops unexpectedly,
	// before the client begins automatically reconnecting.
	Disconnected func()

	// Reconnected, if set, is called after the client re-establishes the IRC
	// link and rejoins the channel following an unexpected drop.
	Reconnected func()

	// Kicked, if set, is called when a channel operator kicks us from #ebooks,
	// with the op's nick and stated reason. A kick is deliberate, so the client
	// does NOT rejoin on its own (auto-rejoining after a kick is how you get
	// banned). If nil, the kick is reported through Erred instead.
	Kicked func(by, reason string)

	// Progress, if set, returns the io.Writer used to report download progress
	// for a given file. It may return nil.
	Progress func(filename string, size int64) io.Writer
}

// IrcClient wraps an IRC connection with the shared "search for and download
// books" orchestration used by every OpenBooks interface.
type IrcClient struct {
	Conn *irc.Conn

	saveDir    string // directory where downloaded files are written
	version    string // CTCP VERSION reply
	serverName string // used for PONG replies and reconnects
	enableTLS  bool   // whether the connection uses TLS (for reconnects)
	baseNick   string // the configured nick; restored on every reconnect
	servers    IrcServers

	// kicked is set when an op kicks us. While set we don't rejoin on 404/442
	// (that would be an auto-rejoin by another route). A fresh connection
	// (reconnect) clears it.
	kicked atomic.Bool

	// joinedAt is when we last joined #ebooks (UnixNano), 0 while not in it.
	joinedAt atomic.Int64
}

// NewIrcClient creates a client whose downloaded files are written to saveDir.
// version is reported to the IRC server in response to CTCP VERSION queries.
func NewIrcClient(username, version, saveDir string) *IrcClient {
	return &IrcClient{
		Conn:     irc.New(username, version),
		saveDir:  saveDir,
		version:  version,
		baseNick: username,
	}
}

// Username returns the IRC nick of this client.
func (c *IrcClient) Username() string { return c.Conn.CurrentNick() }

// Servers returns the most recently parsed channel user list.
func (c *IrcClient) Servers() IrcServers { return c.servers }

// Connect joins the IRC server and the #ebooks channel.
func (c *IrcClient) Connect(server string, enableTLS bool) error {
	c.serverName = server
	c.enableTLS = enableTLS
	return Join(c.Conn, server, enableTLS)
}

// Disconnect closes the IRC connection.
func (c *IrcClient) Disconnect() { c.Conn.Disconnect() }

// Reconnect drops the current IRC link so the reader loop started by
// StartReader re-establishes it from scratch. Use it when the link looks alive
// but isn't working (e.g. requests go unanswered). It's a no-op for the
// connection's lifetime if StartReader isn't running.
func (c *IrcClient) Reconnect() {
	log.Printf("IRC: forcing a reconnect for %s", c.Username())
	c.Conn.Disconnect()
}

// Search sends a query to the search bot. Results are delivered via Handlers.
// It blocks until the client has been in #ebooks for JoinSettle (see
// SettleRemaining).
func (c *IrcClient) Search(searchBot, query string) {
	c.WaitSettled(context.Background())
	SearchBook(c.Conn, searchBot, query)
}

// Download requests a book by its full result line. The file is delivered via
// Handlers.
// Like Search, it first waits until the client has settled in #ebooks.
func (c *IrcClient) Download(book string) {
	c.WaitSettled(context.Background())
	DownloadBook(c.Conn, book)
}

// SettleRemaining reports how long until it's safe to speak in #ebooks: zero
// once we've been in the channel for JoinSettle. While not yet joined it
// returns JoinSettle as an estimate.
func (c *IrcClient) SettleRemaining() time.Duration {
	j := c.joinedAt.Load()
	if j == 0 {
		return JoinSettle
	}
	return max(time.Until(time.Unix(0, j).Add(JoinSettle)), 0)
}

// WaitSettled blocks until we've been in #ebooks for JoinSettle, ctx is done,
// or (if we never manage to join) joinWaitLimit passes. It only returns an
// error when ctx is done.
func (c *IrcClient) WaitSettled(ctx context.Context) error {
	giveUp := time.Now().Add(joinWaitLimit)
	for {
		var wait time.Duration
		if j := c.joinedAt.Load(); j != 0 {
			if wait = time.Until(time.Unix(0, j).Add(JoinSettle)); wait <= 0 {
				return nil
			}
		} else {
			if time.Now().After(giveUp) {
				return nil
			}
			wait = 100 * time.Millisecond // poll until the join lands
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// StartReader begins processing IRC events in a goroutine, dispatching to the
// given handlers. If the IRC link drops unexpectedly, it automatically
// reconnects and resumes, so every interface (web, CLI, Discord) keeps a live
// connection without intervention. It returns immediately; the loop runs until
// ctx is cancelled.
func (c *IrcClient) StartReader(ctx context.Context, h Handlers) {
	go c.readLoop(ctx, c.eventHandlers(h), h)
}

// readLoop runs the blocking reader and reconnects with capped exponential
// backoff whenever the link drops without ctx being cancelled.
func (c *IrcClient) readLoop(ctx context.Context, handler EventHandler, h Handlers) {
	const (
		minBackoff = 2 * time.Second
		maxBackoff = 2 * time.Minute
	)
	backoff := minBackoff

	for {
		// Blocks until the link drops (scanner returns) or ctx is cancelled.
		StartReader(ctx, c.Conn, handler)
		if ctx.Err() != nil {
			return
		}

		// The reader returned but we weren't asked to stop: the link dropped.
		if h.Disconnected != nil {
			h.Disconnected()
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}

			if err := c.reconnect(); err != nil {
				invoke(h.Erred, err)
				backoff = min(backoff*2, maxBackoff)
				continue
			}

			backoff = minBackoff
			if h.Reconnected != nil {
				h.Reconnected()
			}
			break
		}
	}
}

// reconnect closes the dead socket and re-establishes the IRC connection,
// rejoining the channel.
func (c *IrcClient) reconnect() error {
	c.Conn.Disconnect()
	c.Conn.SetNick(c.baseNick)
	c.kicked.Store(false)
	c.joinedAt.Store(0)
	return Join(c.Conn, c.serverName, c.enableTLS)
}

// eventHandlers builds the IRC event dispatch table for the given Handlers.
func (c *IrcClient) eventHandlers(h Handlers) EventHandler {
	handler := EventHandler{}

	handler[Ping] = func(line string) {
		// The server pings us with "PING :<token>" and expects the exact token
		// echoed back as "PONG :<token>". Replying with anything else (e.g. a
		// fixed server address) fails the ping check and gets us killed with a
		// "Ping timeout", silently dropping the IRC link mid-session.
		if idx := strings.Index(line, "PING"); idx != -1 {
			if token := strings.TrimSpace(line[idx+len("PING"):]); token != "" {
				c.Conn.Pong(token)
				return
			}
		}
		c.Conn.Pong(c.serverName)
	}
	handler[Version] = func(line string) { SendVersionInfo(c.Conn, line, c.version) }

	// Connection health. Join() sends JOIN on a fixed delay after NICK/USER; if
	// registration takes longer than that (slow ident/DNS lookups, a nick
	// collision with our own ghost after a drop) the JOIN is ignored and we end
	// up connected — answering PINGs — but not in #ebooks, so every search goes
	// nowhere. These handlers make sure we always end up registered and joined.
	handler[Welcome] = func(string) {
		// Registration is complete: (re)join. Joining twice is harmless.
		c.Conn.JoinChannel("ebooks")
	}
	handler[NickInUse] = func(string) {
		// Usually our own previous session that the server hasn't timed out yet.
		nick := fmt.Sprintf("%s_%d", c.baseNick, time.Now().Unix()%1000)
		log.Printf("IRC: nick %q is in use, retrying as %q", c.Conn.CurrentNick(), nick)
		c.Conn.Nick(nick)
	}
	handler[NotInChannel] = func(line string) {
		if c.kicked.Load() {
			// We were kicked; rejoining here would just be an auto-rejoin.
			return
		}
		log.Printf("IRC: not able to send to #ebooks, rejoining: %s", line)
		c.joinedAt.Store(0)
		c.Conn.JoinChannel("ebooks")
	}
	handler[Kicked] = func(line string) {
		// ":op!user@host KICK #ebooks <victim> :reason"
		fields := strings.Fields(line)
		if len(fields) < 4 || !strings.EqualFold(fields[3], c.Conn.CurrentNick()) {
			return
		}
		by := strings.TrimPrefix(fields[0], ":")
		if i := strings.Index(by, "!"); i != -1 {
			by = by[:i]
		}
		reason := ""
		if i := strings.Index(line, " :"); i != -1 {
			reason = line[i+2:]
		}
		// Ops kick on purpose (e.g. for looking like a bot). Don't rejoin:
		// auto-rejoining after a kick escalates to a ban. Report it instead.
		c.kicked.Store(true)
		c.joinedAt.Store(0)
		log.Printf("IRC: kicked from %s by %s (%s); not rejoining", fields[2], by, reason)
		if h.Kicked != nil {
			h.Kicked(by, reason)
			return
		}
		invoke(h.Erred, fmt.Errorf("kicked from #ebooks by %s: %s", by, reason))
	}
	handler[ServerList] = func(text string) {
		// The end of the NAMES list confirms we're in the channel; start the
		// settle clock on the first one after (re)joining.
		c.joinedAt.CompareAndSwap(0, time.Now().UnixNano())
		c.servers = ParseServers(text)
		if h.ServerList != nil {
			h.ServerList(c.servers)
		}
	}
	if h.Message != nil {
		handler[Message] = h.Message
	}

	handler[SearchResult] = func(text string) {
		path, err := DownloadExtractDCCString(c.saveDir, text, c.progressFor(h, text))
		if err != nil {
			c.cleanupTemp(text)
			invoke(h.Erred, err)
			return
		}
		books, parseErrors, err := ParseSearchFile(path)
		if err != nil {
			os.Remove(path)
			invoke(h.Erred, err)
			return
		}
		if len(books) == 0 && len(parseErrors) == 0 {
			os.Remove(path)
			if h.NoResults != nil {
				h.NoResults()
			}
			return
		}
		if h.SearchResults != nil {
			h.SearchResults(books, parseErrors, path)
		}
	}

	handler[BookResult] = func(text string) {
		path, err := DownloadExtractDCCString(c.saveDir, text, c.progressFor(h, text))
		if err != nil {
			c.cleanupTemp(text)
			invoke(h.Erred, err)
			return
		}
		if h.BookDownloaded != nil {
			h.BookDownloaded(path)
		}
	}

	handler[NoResults] = func(string) {
		if h.NoResults != nil {
			h.NoResults()
		}
	}
	handler[BadServer] = func(string) {
		if h.BadServer != nil {
			h.BadServer()
		}
	}
	handler[SearchAccepted] = func(string) {
		if h.SearchAccepted != nil {
			h.SearchAccepted()
		}
	}
	handler[MatchesFound] = func(count string) {
		if h.MatchesFound != nil {
			h.MatchesFound(count)
		}
	}

	return handler
}

// progressFor resolves the progress writer (if any) for a given DCC string.
func (c *IrcClient) progressFor(h Handlers, dccStr string) io.Writer {
	if h.Progress == nil {
		return nil
	}
	d, err := dcc.ParseString(dccStr)
	if err != nil {
		return nil
	}
	return h.Progress(d.Filename, d.Size)
}

// cleanupTemp removes the partial ".temp" file left behind by a failed transfer.
func (c *IrcClient) cleanupTemp(dccStr string) {
	d, err := dcc.ParseString(dccStr)
	if err != nil {
		return
	}
	os.Remove(filepath.Join(c.saveDir, d.Filename+".temp"))
}

func invoke(fn func(error), err error) {
	if fn != nil {
		fn(err)
	}
}
