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
	"time"

	"github.com/evan-buss/openbooks/core"
	"github.com/evan-buss/openbooks/util"
)

// Errors returned by the pool. They are safe to surface directly to users in
// Discord.
var (
	ErrNoResults      = errors.New("no results found for your query")
	ErrBadServer      = errors.New("that server is not available, try a different result")
	ErrTimeout        = errors.New("timed out waiting for a response from IRC")
	ErrNoAck          = errors.New("the IRC search bot didn't respond — it may be down, please try again later")
	ErrConnectionLost = errors.New("lost the connection to IRC, please try again")
	ErrJoinTimeout    = errors.New("couldn't join the #ebooks channel on IRC, please try again")
	ErrKicked         = errors.New("an #ebooks channel operator kicked the bot's IRC connection, please try again in a few minutes")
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

	// DefaultMaxConnections bounds how many IRC connections the bot opens at
	// once. Each search or download gets its own connection, so this is also how
	// many can run in parallel; further requests wait for a free slot. Keep it
	// small: IRC networks limit connections per host.
	DefaultMaxConnections = 3
)

// Variables so tests can shorten them.
var (
	searchAckTimeout = defaultSearchAckTimeout
	joinTimeout      = defaultJoinTimeout
)

// Pool runs every search and download on its own short-lived IRC connection,
// the same way the web server gives each browser its own connection. Nothing is
// shared between requests, so one stuck or dropped connection can only fail the
// request that owns it, and requests from different users run in parallel (up
// to MaxConnections at once).
//
// The IRC/DCC/search work itself is still done by core.IrcClient; the pool only
// manages connection lifetimes, the search rate limit, and correlating results
// with the caller.
type Pool struct {
	ctx       context.Context // parent for every connection; cancelled on shutdown
	cfg       Config
	saveDir   string
	slots     chan int // free connection slot numbers (each maps to a nick)
	logLine   func(string)
	logCloser io.Closer

	rateMu     sync.Mutex
	lastSearch time.Time
}

// NewPool prepares the download directory and (optionally) the raw IRC log
// file. It doesn't connect to anything; connections are opened per request.
func NewPool(ctx context.Context, cfg Config) (*Pool, error) {
	saveDir := filepath.Join(cfg.DownloadDir, "books")
	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating download directory: %w", err)
	}

	max := cfg.MaxConnections
	if max <= 0 {
		max = DefaultMaxConnections
	}
	p := &Pool{ctx: ctx, cfg: cfg, saveDir: saveDir, slots: make(chan int, max)}
	for i := 1; i <= max; i++ {
		p.slots <- i
	}

	// When logging is enabled, every connection writes its raw IRC lines to one
	// shared file (instead of a new file per request).
	if cfg.Log {
		logger, closer, err := util.CreateLogFile(cfg.UserName, cfg.DownloadDir)
		if err != nil {
			log.Printf("Could not create IRC log file: %v", err)
		} else {
			p.logCloser = closer
			p.logLine = func(text string) { logger.Println(text) }
			log.Printf("Logging raw IRC traffic to %s", filepath.Join(cfg.DownloadDir, "logs"))
		}
	}
	return p, nil
}

// Close releases pool resources. In-flight connections are closed when the
// context passed to NewPool is cancelled.
func (p *Pool) Close() {
	if p.logCloser != nil {
		p.logCloser.Close()
	}
}

// Search opens a connection, sends the query, returns the parsed results and
// closes the connection. onWait, if non-nil, is called once if the request has
// to wait for a free connection slot.
func (p *Pool) Search(ctx context.Context, query string, onWait func()) ([]core.BookDetail, error) {
	c, err := p.open(ctx, onWait)
	if err != nil {
		return nil, err
	}
	defer c.close()

	if err := p.waitForRateLimit(ctx); err != nil {
		return nil, err
	}

	c.client.Search(p.cfg.SearchBot, query)
	if p.cfg.Debug {
		log.Printf("[debug] %s sent search for %q to @%s", c.nick, query, p.cfg.SearchBot)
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
			log.Printf("Discord: @%s never acknowledged search %q", p.cfg.SearchBot, query)
			return nil, ErrNoAck
		}
	}
}

// Download opens a connection, requests a book by its full result line, waits
// for the DCC transfer and returns the saved file's path.
func (p *Pool) Download(ctx context.Context, bookLine string, onWait func()) (string, error) {
	c, err := p.open(ctx, onWait)
	if err != nil {
		return "", err
	}
	defer c.close()

	c.client.Download(bookLine)
	if p.cfg.Debug {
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

// waitForRateLimit enforces the minimum interval between searches across all
// connections, so parallel requests don't hammer the search bot.
func (p *Pool) waitForRateLimit(ctx context.Context) error {
	p.rateMu.Lock()
	defer p.rateMu.Unlock()
	if wait := time.Until(p.lastSearch.Add(p.cfg.RateLimit)); wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	p.lastSearch = time.Now()
	return nil
}

// conn is one short-lived IRC connection serving a single request.
type conn struct {
	nick   string
	client *core.IrcClient
	cancel context.CancelFunc
	slot   int
	pool   *Pool

	joined   chan struct{}
	accepted chan struct{}
	results  chan []core.BookDetail
	book     chan string
	errs     chan error
}

// open takes a free slot, connects with that slot's nick, and waits until the
// connection has joined #ebooks.
func (p *Pool) open(ctx context.Context, onWait func()) (*conn, error) {
	var slot int
	select {
	case slot = <-p.slots:
	default:
		if onWait != nil {
			onWait()
		}
		select {
		case slot = <-p.slots:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	nick := fmt.Sprintf("%s%d", p.cfg.UserName, slot)
	c := &conn{
		nick:     nick,
		client:   core.NewIrcClient(nick, p.cfg.Version, p.saveDir),
		slot:     slot,
		pool:     p,
		joined:   make(chan struct{}),
		accepted: make(chan struct{}, 1),
		results:  make(chan []core.BookDetail, 1),
		book:     make(chan string, 1),
		errs:     make(chan error, 1),
	}

	if err := c.client.Connect(p.cfg.Server, p.cfg.EnableTLS); err != nil {
		p.slots <- slot
		return nil, fmt.Errorf("connecting to IRC: %w", err)
	}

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
		// A drop mid-request loses whatever we asked for, so fail fast rather
		// than waiting out the timeout on a fresh connection that never asked.
		Disconnected: func() { send(c.errs, ErrConnectionLost) },
		// Kicked by an op: this connection can't do anything more (core won't
		// rejoin), so fail the request now instead of waiting out the timeout.
		Kicked: func(by, reason string) {
			log.Printf("%s was kicked from #ebooks by %s: %s", nick, by, reason)
			send(c.errs, ErrKicked)
		},
		Progress: func(filename string, size int64) io.Writer {
			log.Printf("Receiving %q (%s)", filename, humanBytes(size))
			if p.cfg.Debug {
				return newProgressLogger(filename, size)
			}
			return nil
		},
		Message: p.logLine,
	}

	cctx, cancel := context.WithCancel(p.ctx)
	c.cancel = cancel
	c.client.StartReader(cctx, handlers)

	select {
	case <-c.joined:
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

// close stops the reader (so it doesn't auto-reconnect), quits IRC, and frees
// the slot.
func (c *conn) close() {
	c.cancel()
	c.client.Disconnect()
	c.pool.slots <- c.slot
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
