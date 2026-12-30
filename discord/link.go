package discord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evan-buss/openbooks/core"
	"github.com/evan-buss/openbooks/util"
)

// Errors returned by the link. They are safe to surface directly to users in
// Discord.
var (
	ErrNoResults      = errors.New("no results found for your query")
	ErrBadServer      = errors.New("that server is not available, try a different result")
	ErrTimeout        = errors.New("timed out waiting for a response from IRC")
	ErrNoAck          = errors.New("the IRC search bot didn't respond — it may be down, please try again later")
	ErrConnectionLost = errors.New("lost the connection to IRC, please try again")
	ErrJoinTimeout    = errors.New("couldn't join the #ebooks channel on IRC, please try again")
	ErrKicked         = errors.New("an #ebooks channel operator kicked us from IRC")
)

const (
	// IRC searches are queued server-side and downloads stream over DCC, which
	// on a slow path (e.g. a hosted server reaching a residential #ebooks server)
	// can take several minutes. Keep these generous so the bot waits for a slow
	// transfer rather than reporting a false timeout while it's still in flight.
	// Discord deferred interactions stay valid ~15 min, so we stay under that.
	searchTimeout   = 8 * time.Minute
	downloadTimeout = 13 * time.Minute

	// The search bot acknowledges a query ("...has been accepted") within
	// seconds, long before results arrive. Hearing nothing at all for this long
	// means it isn't going to answer.
	defaultSearchAckTimeout = 2 * time.Minute

	// How long to wait for a fresh connection to register and join #ebooks.
	defaultJoinTimeout = 60 * time.Second

	// How long to stay quiet after joining before saying anything in #ebooks.
	// @Search silently ignores a search sent the instant someone joins (an
	// anti-bot rule): tested Dec 2026, an immediate search got no answer while
	// the same search 20s after joining was accepted in under 2s.
	defaultSettle = 20 * time.Second

	// How long the connection stays up after the last request before we quit.
	// Long enough that a search followed by picking a book (or a few searches
	// in a row) reuses one connection, like a person with a client open.
	defaultLinger = 20 * time.Minute

	// After an op kicks us, stay off IRC this long. Coming straight back after
	// a kick is what gets a host banned (which would take the web UI down too).
	defaultKickCooldown = 30 * time.Minute
)

// Variables so tests can shorten them.
var (
	searchAckTimeout = defaultSearchAckTimeout
	joinTimeout      = defaultJoinTimeout
	settle           = defaultSettle
	linger           = defaultLinger
	kickCooldown     = defaultKickCooldown
)

// Link is the Discord bot's presence on IRC, shaped to look like one person
// using an ordinary client rather than a bot:
//
//   - one connection, under one ordinary nick (Config.Nick);
//   - opened only when a Discord request arrives, kept open for linger after
//     the last request, then closed with QUIT — never idling in #ebooks for
//     days, and not joining and quitting for every single request;
//   - nothing is said in #ebooks until settle after joining (@Search ignores
//     anyone who searches the instant they join);
//   - requests run one at a time (searches are rate limited anyway);
//   - after a kick, no reconnecting for kickCooldown.
//
// A connection that fails a request (timeout, drop, no acknowledgement) is
// thrown away and the next request dials a fresh one, so a wedged link can only
// ever fail the one request that found it wedged.
//
// The IRC/DCC/search work itself is still done by core.IrcClient; the link only
// manages the connection's lifetime, the search rate limit, and handing results
// to the caller.
type Link struct {
	ctx       context.Context // parent for every connection; cancelled on shutdown
	cfg       Config
	saveDir   string
	busy      chan struct{} // holds a token while a request is running
	logLine   func(string)
	logCloser io.Closer

	mu          sync.Mutex
	idle        *conn       // the open connection while no request is using it
	idleTimer   *time.Timer // closes idle after linger
	kickedUntil time.Time

	lastSearch time.Time // only touched while holding busy
}

// NewLink prepares the download directory and (optionally) the raw IRC log
// file. It doesn't connect to anything; that happens on the first request.
func NewLink(ctx context.Context, cfg Config) (*Link, error) {
	if cfg.Nick == "" {
		return nil, errors.New("an IRC nick is required")
	}
	saveDir := filepath.Join(cfg.DownloadDir, "books")
	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating download directory: %w", err)
	}
	l := &Link{ctx: ctx, cfg: cfg, saveDir: saveDir, busy: make(chan struct{}, 1)}

	// When logging is enabled, every connection writes its raw IRC lines to one
	// shared file (instead of a new file per connection).
	if cfg.Log {
		logger, closer, err := util.CreateLogFile(cfg.Nick, cfg.DownloadDir)
		if err != nil {
			log.Printf("Could not create IRC log file: %v", err)
		} else {
			l.logCloser = closer
			l.logLine = func(text string) { logger.Println(text) }
			log.Printf("Logging raw IRC traffic to %s", filepath.Join(cfg.DownloadDir, "logs"))
		}
	}
	return l, nil
}

// Close quits IRC if connected and releases resources.
func (l *Link) Close() {
	l.mu.Lock()
	c := l.takeIdleLocked()
	l.mu.Unlock()
	if c != nil {
		c.close()
	}
	if l.logCloser != nil {
		l.logCloser.Close()
	}
}

// Search sends the query, returning the parsed results. onWait, if non-nil, is
// called once if the request has to wait for another request to finish.
func (l *Link) Search(ctx context.Context, query string, onWait func()) (books []core.BookDetail, err error) {
	c, err := l.acquire(ctx, onWait)
	if err != nil {
		return nil, err
	}
	defer func() { l.release(c, err) }()

	if err := c.waitSettled(ctx); err != nil {
		return nil, err
	}
	if err := l.waitForRateLimit(ctx); err != nil {
		return nil, err
	}

	c.client.Search(l.cfg.SearchBot, query)
	if l.cfg.Debug {
		log.Printf("[debug] %s sent search for %q to @%s", c.nick, query, l.cfg.SearchBot)
	}

	deadline := time.After(searchTimeout)
	ackDeadline := time.After(searchAckTimeout)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-c.errs:
			return nil, err
		case <-deadline:
			return nil, ErrTimeout
		case books := <-c.results:
			return books, nil
		case <-c.accepted:
			ackDeadline = nil // the search bot has it; now just wait for results
		case <-ackDeadline:
			log.Printf("Discord: @%s never acknowledged search %q", l.cfg.SearchBot, query)
			return nil, ErrNoAck
		}
	}
}

// Download requests a book by its full result line, waits for the DCC transfer
// and returns the saved file's path.
func (l *Link) Download(ctx context.Context, bookLine string, onWait func()) (path string, err error) {
	c, err := l.acquire(ctx, onWait)
	if err != nil {
		return "", err
	}
	defer func() { l.release(c, err) }()

	if err := c.waitSettled(ctx); err != nil {
		return "", err
	}
	c.client.Download(bookLine)
	if l.cfg.Debug {
		log.Printf("[debug] %s sent download request: %s", c.nick, bookLine)
	}

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-c.errs:
		return "", err
	case <-time.After(downloadTimeout):
		return "", ErrTimeout
	case path := <-c.book:
		return path, nil
	}
}

// waitForRateLimit enforces the minimum interval between searches. Only called
// while holding busy.
func (l *Link) waitForRateLimit(ctx context.Context) error {
	if wait := time.Until(l.lastSearch.Add(l.cfg.RateLimit)); wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	l.lastSearch = time.Now()
	return nil
}

// acquire waits for any running request to finish, then hands back the open
// connection (or dials one). The caller must pass the result to release.
func (l *Link) acquire(ctx context.Context, onWait func()) (*conn, error) {
	select {
	case l.busy <- struct{}{}:
	default:
		if onWait != nil {
			onWait()
		}
		select {
		case l.busy <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	l.mu.Lock()
	c := l.takeIdleLocked()
	until := l.kickedUntil
	l.mu.Unlock()

	if wait := time.Until(until); wait > 0 {
		if c != nil {
			c.close()
		}
		<-l.busy
		return nil, fmt.Errorf("%w; staying off IRC for a while, try again in %d minutes",
			ErrKicked, int(wait.Minutes())+1)
	}

	if c != nil && c.dead.Load() {
		c.close()
		c = nil
	}
	if c == nil {
		var err error
		if c, err = l.dial(ctx); err != nil {
			<-l.busy
			return nil, err
		}
	}
	c.drain()
	return c, nil
}

// release keeps a healthy connection open for linger, or throws a failed one
// away, then lets the next request run.
func (l *Link) release(c *conn, err error) {
	healthy := !c.dead.Load() &&
		(err == nil || errors.Is(err, ErrNoResults) || errors.Is(err, ErrBadServer))
	if healthy {
		l.mu.Lock()
		l.idle = c
		l.idleTimer = time.AfterFunc(linger, func() {
			l.mu.Lock()
			if l.idle != c {
				l.mu.Unlock()
				return // a request picked it up in the meantime
			}
			l.takeIdleLocked()
			l.mu.Unlock()
			log.Printf("Discord: no requests for %s, leaving IRC", linger)
			c.close()
		})
		l.mu.Unlock()
	} else {
		c.close()
	}
	<-l.busy
}

// takeIdleLocked removes and returns the idle connection, if any.
func (l *Link) takeIdleLocked() *conn {
	if l.idleTimer != nil {
		l.idleTimer.Stop()
		l.idleTimer = nil
	}
	c := l.idle
	l.idle = nil
	return c
}

// dropIfIdle closes c if it's sitting idle (not serving a request). A request
// that's using c finds out through c.errs and throws it away itself.
func (l *Link) dropIfIdle(c *conn) {
	l.mu.Lock()
	if l.idle != c {
		l.mu.Unlock()
		return
	}
	l.takeIdleLocked()
	l.mu.Unlock()
	c.close()
}

// conn is one IRC connection.
type conn struct {
	nick      string
	client    *core.IrcClient
	cancel    context.CancelFunc
	dead      atomic.Bool // dropped or kicked: never reuse
	closeOnce sync.Once
	joinedAt  time.Time // when the join was confirmed; set before dial returns

	joined   chan struct{}
	accepted chan struct{}
	results  chan []core.BookDetail
	book     chan string
	errs     chan error
}

// waitSettled blocks until the connection has been in #ebooks for settle, so
// we never talk the instant we join (see defaultSettle).
func (c *conn) waitSettled(ctx context.Context) error {
	wait := time.Until(c.joinedAt.Add(settle))
	if wait <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

// drain discards anything left over from a previous request.
func (c *conn) drain() {
	for {
		select {
		case <-c.accepted:
		case <-c.results:
		case <-c.book:
		case <-c.errs:
		default:
			return
		}
	}
}

// dial connects, and waits until the connection has joined #ebooks.
func (l *Link) dial(ctx context.Context) (*conn, error) {
	nick := l.cfg.Nick
	c := &conn{
		nick:     nick,
		client:   core.NewIrcClient(nick, l.cfg.Version, l.saveDir),
		joined:   make(chan struct{}),
		accepted: make(chan struct{}, 1),
		results:  make(chan []core.BookDetail, 1),
		book:     make(chan string, 1),
		errs:     make(chan error, 1),
	}

	if err := c.client.Connect(l.cfg.Server, l.cfg.EnableTLS); err != nil {
		return nil, fmt.Errorf("connecting to IRC: %w", err)
	}
	log.Printf("Discord: connected to IRC as %s", nick)

	var joinOnce sync.Once
	handlers := core.Handlers{
		// The server sends the channel's user list right after we join, so the
		// first list marks the connection as ready.
		ServerList:     func(core.IrcServers) { joinOnce.Do(func() { close(c.joined) }) },
		SearchAccepted: func() { send(c.accepted, struct{}{}) },
		SearchResults: func(books []core.BookDetail, _ []core.ParseError, path string) {
			os.Remove(path)
			send(c.results, books)
		},
		BookDownloaded: func(path string) {
			log.Printf("Transfer complete: %s", path)
			send(c.book, path)
		},
		NoResults: func() { send(c.errs, ErrNoResults) },
		BadServer: func() { send(c.errs, ErrBadServer) },
		Erred:     func(err error) { send(c.errs, err) },
		// A drop loses whatever we asked for, so fail the request now rather
		// than waiting out the timeout. Never let core's auto-reconnect revive
		// it: the next request dials fresh.
		Disconnected: func() {
			c.dead.Store(true)
			send(c.errs, ErrConnectionLost)
			go l.dropIfIdle(c)
		},
		// Kicked by an op: leave, and stay away for kickCooldown.
		Kicked: func(by, reason string) {
			log.Printf("Discord: %s was kicked from #ebooks by %s (%s); staying off IRC for %s", nick, by, reason, kickCooldown)
			l.mu.Lock()
			l.kickedUntil = time.Now().Add(kickCooldown)
			l.mu.Unlock()
			c.dead.Store(true)
			send(c.errs, fmt.Errorf("%w; staying off IRC for %d minutes", ErrKicked, int(kickCooldown.Minutes())))
			go l.dropIfIdle(c)
		},
		Progress: func(filename string, size int64) io.Writer {
			log.Printf("Receiving %q (%s)", filename, humanBytes(size))
			if l.cfg.Debug {
				return newProgressLogger(filename, size)
			}
			return nil
		},
		Message: l.logLine,
	}

	cctx, cancel := context.WithCancel(l.ctx)
	c.cancel = cancel
	c.client.StartReader(cctx, handlers)

	select {
	case <-c.joined:
		c.joinedAt = time.Now()
		return c, nil
	case <-ctx.Done():
		c.close()
		return nil, ctx.Err()
	case <-cctx.Done():
		c.close()
		return nil, cctx.Err()
	case <-time.After(joinTimeout):
		c.close()
		return nil, ErrJoinTimeout
	}
}

// close stops the reader (so core doesn't auto-reconnect) and quits IRC. Safe
// to call more than once.
func (c *conn) close() {
	c.closeOnce.Do(func() {
		c.dead.Store(true)
		c.cancel()
		c.client.Disconnect()
	})
}

// send delivers v without blocking; only the first value matters.
func send[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}

// progressLogger is an io.Writer that periodically logs transfer progress.
type progressLogger struct {
	name    string
	total   int64
	written int64
	lastLog time.Time
}

func newProgressLogger(name string, total int64) *progressLogger {
	return &progressLogger{name: name, total: total, lastLog: time.Now()}
}

func (p *progressLogger) Write(b []byte) (int, error) {
	p.written += int64(len(b))
	if time.Since(p.lastLog) >= 2*time.Second || p.written == p.total {
		p.lastLog = time.Now()
		pct := 0.0
		if p.total > 0 {
			pct = 100 * float64(p.written) / float64(p.total)
		}
		log.Printf("[debug] %s: %s / %s (%.0f%%)", p.name, humanBytes(p.written), humanBytes(p.total), pct)
	}
	return len(b), nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
