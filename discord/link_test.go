package discord

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evan-buss/openbooks/core"
)

// searchMode controls how the fake server answers a search.
type searchMode int

const (
	answerNoResults searchMode = iota // accept, wait, then "Sorry"
	answerNothing                     // never respond
	dropConnection                    // hang up when the search arrives
	kickOnSearch                      // an op kicks us when the search arrives
)

// fakeNetwork is a tiny IRC server: it answers JOIN with a NAMES list and
// answers searches according to mode. It records nicks and open connections.
type fakeNetwork struct {
	addr      string
	mode      searchMode
	sendNames bool
	delay     time.Duration

	mu       sync.Mutex
	nicks    []string
	joinedAt time.Time // last JOIN
	spokeAt  time.Time // first channel message after the last JOIN
	open     atomic.Int32
	dials    atomic.Int32
}

func newFakeNetwork(t *testing.T, mode searchMode) *fakeNetwork {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeNetwork{addr: ln.Addr().String(), mode: mode, sendNames: true, delay: time.Second}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.open.Add(1)
			f.dials.Add(1)
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeNetwork) serve(c net.Conn) {
	defer f.open.Add(-1)
	defer c.Close()
	nick := "?"
	sc := bufio.NewScanner(c)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "PRIVMSG #ebooks :") {
			f.markSpoke()
		}
		switch {
		case strings.HasPrefix(line, "NICK "):
			nick = strings.TrimPrefix(line, "NICK ")
			f.mu.Lock()
			f.nicks = append(f.nicks, nick)
			f.mu.Unlock()
		case strings.HasPrefix(line, "JOIN #ebooks"):
			f.mu.Lock()
			f.joinedAt, f.spokeAt = time.Now(), time.Time{}
			f.mu.Unlock()
			if !f.sendNames {
				continue
			}
			c.Write([]byte(":irc.test 353 " + nick + " = #ebooks :" + nick + " @search\r\n"))
			c.Write([]byte(":irc.test 366 " + nick + " #ebooks :End of /NAMES list.\r\n"))
		case strings.HasPrefix(line, "PRIVMSG #ebooks :@search"):
			switch f.mode {
			case answerNoResults:
				c.Write([]byte(":search!s@h NOTICE " + nick + " :Your search has been accepted. Searching...\r\n"))
				time.Sleep(f.delay)
				c.Write([]byte(":search!s@h NOTICE " + nick + " :Sorry, your search returned no matches.\r\n"))
			case dropConnection:
				return
			case kickOnSearch:
				c.Write([]byte(":fruitloops!f@h KICK #ebooks " + nick + " :bot\r\n"))
			}
		case strings.HasPrefix(line, "PRIVMSG #ebooks :!"):
			c.Write([]byte(":bookbot!b@h NOTICE " + nick + " :That server is offline, please try another server.\r\n"))
		case strings.HasPrefix(line, "QUIT"):
			return
		}
	}
}

// markSpoke records the first channel message after a JOIN.
func (f *fakeNetwork) markSpoke() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.spokeAt.IsZero() {
		f.spokeAt = time.Now()
	}
}

func (f *fakeNetwork) seenNicks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.nicks...)
}

func newTestLink(t *testing.T, f *fakeNetwork) *Link {
	t.Helper()
	shorten(t, &core.JoinSettle, 0) // tests that care set their own
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	l, err := NewLink(ctx, Config{
		DownloadDir: t.TempDir(),
		Nick:        "ianedwards",
		Server:      f.addr,
		SearchBot:   "search",
		Version:     "OpenBooks test",
	})
	if err != nil {
		t.Fatalf("NewLink: %v", err)
	}
	t.Cleanup(l.Close)
	return l
}

func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

func waitClosed(t *testing.T, f *fakeNetwork) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.open.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d IRC connection(s) still open", f.open.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Back-to-back requests reuse one connection under one nick, like a person
// with a client open, rather than joining and quitting for every request.
func TestReusesConnectionBetweenRequests(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	l := newTestLink(t, f)

	for i := 0; i < 2; i++ {
		if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoResults) {
			t.Fatalf("search %d: err = %v, want ErrNoResults", i, err)
		}
	}
	if _, err := l.Download(context.Background(), "!bookbot Frank Herbert - Dune.epub", nil); !errors.Is(err, ErrBadServer) {
		t.Fatalf("download: err = %v, want ErrBadServer", err)
	}
	if d := f.dials.Load(); d != 1 {
		t.Errorf("dialled %d times, want 1", d)
	}
	if n := f.seenNicks(); len(n) != 1 || n[0] != "ianedwards" {
		t.Errorf("nicks = %v, want [ianedwards]", n)
	}
	if f.open.Load() != 1 {
		t.Errorf("connection should stay open between requests")
	}
}

// With nothing to do, we leave IRC instead of idling in #ebooks for days.
func TestLeavesAfterLinger(t *testing.T) {
	shorten(t, &linger, 300*time.Millisecond)
	f := newFakeNetwork(t, answerNoResults)
	l := newTestLink(t, f)

	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoResults) {
		t.Fatalf("err = %v, want ErrNoResults", err)
	}
	waitClosed(t, f)

	// The next request simply dials again.
	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoResults) {
		t.Fatalf("err = %v, want ErrNoResults", err)
	}
	if d := f.dials.Load(); d != 2 {
		t.Errorf("dialled %d times, want 2", d)
	}
}

// Requests run one at a time on the one connection; a request that has to
// wait says so.
func TestRequestsRunOneAtATime(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	l := newTestLink(t, f)

	var wg sync.WaitGroup
	var waits atomic.Int32
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = l.Search(context.Background(), "dune", func() { waits.Add(1) })
		}(i)
		time.Sleep(100 * time.Millisecond)
	}
	wg.Wait()

	for i, err := range errs {
		if !errors.Is(err, ErrNoResults) {
			t.Fatalf("search %d: err = %v, want ErrNoResults", i, err)
		}
	}
	if waits.Load() != 1 {
		t.Errorf("onWait called %d times, want 1", waits.Load())
	}
	if d := f.dials.Load(); d != 1 {
		t.Errorf("dialled %d times, want 1", d)
	}
}

// A request that fails throws its connection away, so a wedged link can't
// poison the next request.
func TestSearchFailsFastWhenNotAcknowledged(t *testing.T) {
	shorten(t, &searchAckTimeout, 300*time.Millisecond)
	f := newFakeNetwork(t, answerNothing)
	l := newTestLink(t, f)
	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoAck) {
		t.Fatalf("err = %v, want ErrNoAck", err)
	}
	waitClosed(t, f)
}

func TestSearchFailsFastWhenConnectionDrops(t *testing.T) {
	f := newFakeNetwork(t, dropConnection)
	l := newTestLink(t, f)

	start := time.Now()
	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("err = %v, want ErrConnectionLost", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("took %s to notice the dropped connection", elapsed)
	}
	waitClosed(t, f)
}

func TestJoinTimeoutReleasesLink(t *testing.T) {
	shorten(t, &joinTimeout, 500*time.Millisecond)
	f := newFakeNetwork(t, answerNoResults)
	f.sendNames = false
	l := newTestLink(t, f)
	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrJoinTimeout) {
		t.Fatalf("err = %v, want ErrJoinTimeout", err)
	}
	if len(l.busy) != 0 {
		t.Errorf("link still marked busy after a failed request")
	}
	waitClosed(t, f)
}

func TestWaitingRequestRespectsContext(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	l := newTestLink(t, f)
	l.busy <- struct{}{} // another request is running
	defer func() { <-l.busy }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := l.Search(ctx, "dune", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

// After a kick we leave, and later requests fail straight away instead of
// reconnecting: coming back right after a kick is what gets a host banned.
func TestStaysAwayAfterKick(t *testing.T) {
	f := newFakeNetwork(t, kickOnSearch)
	l := newTestLink(t, f)

	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrKicked) {
		t.Fatalf("err = %v, want ErrKicked", err)
	}
	waitClosed(t, f)

	_, err := l.Search(context.Background(), "dune", nil)
	if !errors.Is(err, ErrKicked) || !strings.Contains(err.Error(), "try again in") {
		t.Fatalf("err = %v, want ErrKicked with a retry time", err)
	}
	if d := f.dials.Load(); d != 1 {
		t.Errorf("dialled %d times during the cooldown, want 1", d)
	}
}

// Once the cooldown is over, requests connect again.
func TestReconnectsAfterKickCooldown(t *testing.T) {
	shorten(t, &kickCooldown, 300*time.Millisecond)
	f := newFakeNetwork(t, kickOnSearch)
	l := newTestLink(t, f)

	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrKicked) {
		t.Fatalf("err = %v, want ErrKicked", err)
	}
	time.Sleep(400 * time.Millisecond)
	f.mode = answerNoResults
	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoResults) {
		t.Fatalf("err = %v, want ErrNoResults", err)
	}
}

// We stay quiet for core.JoinSettle after joining: @Search ignores anyone who searches
// the instant they join.
func TestWaitsAfterJoiningBeforeSearching(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	f.delay = 0
	l := newTestLink(t, f)
	core.JoinSettle = 700 * time.Millisecond

	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoResults) {
		t.Fatalf("err = %v, want ErrNoResults", err)
	}
	f.mu.Lock()
	gap := f.spokeAt.Sub(f.joinedAt)
	f.mu.Unlock()
	if gap < core.JoinSettle {
		t.Errorf("searched %s after joining, want at least %s", gap, core.JoinSettle)
	}

	// A connection that's already been in the channel doesn't wait again.
	start := time.Now()
	if _, err := l.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoResults) {
		t.Fatalf("err = %v, want ErrNoResults", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("second search on a settled connection took %s", elapsed)
	}
}
