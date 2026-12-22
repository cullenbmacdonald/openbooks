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
)

// searchMode controls how the fake server answers a search.
type searchMode int

const (
	answerNoResults searchMode = iota // accept, wait, then "Sorry"
	answerNothing                     // never respond
	dropConnection                    // hang up when the search arrives
)

// fakeNetwork is a tiny IRC server: it answers JOIN with a NAMES list and
// answers searches according to mode. It records nicks and open connections.
type fakeNetwork struct {
	addr      string
	mode      searchMode
	sendNames bool
	delay     time.Duration

	mu    sync.Mutex
	nicks []string
	open  atomic.Int32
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
		switch {
		case strings.HasPrefix(line, "NICK "):
			nick = strings.TrimPrefix(line, "NICK ")
			f.mu.Lock()
			f.nicks = append(f.nicks, nick)
			f.mu.Unlock()
		case strings.HasPrefix(line, "JOIN #ebooks") && f.sendNames:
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
			}
		case strings.HasPrefix(line, "PRIVMSG #ebooks :!"):
			c.Write([]byte(":bookbot!b@h NOTICE " + nick + " :That server is offline, please try another server.\r\n"))
		case strings.HasPrefix(line, "QUIT"):
			return
		}
	}
}

func (f *fakeNetwork) seenNicks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.nicks...)
}

func newTestPool(t *testing.T, f *fakeNetwork, max int) *Pool {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p, err := NewPool(ctx, Config{
		DownloadDir:    t.TempDir(),
		UserName:       "tester-bot",
		Server:         f.addr,
		SearchBot:      "search",
		Version:        "OpenBooks test",
		MaxConnections: max,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func waitClosed(t *testing.T, f *fakeNetwork) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.open.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d IRC connection(s) left open after the request finished", f.open.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Two users searching at once each get their own connection and run in
// parallel — the case that used to queue (and time out) behind one shared link.
func TestSearchesRunInParallel(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	f.delay = 3 * time.Second
	p := newTestPool(t, f, 2)

	start := time.Now()
	var wg sync.WaitGroup
	var waited atomic.Bool
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = p.Search(context.Background(), "dune", func() { waited.Store(true) })
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if !errors.Is(err, ErrNoResults) {
			t.Fatalf("search %d: err = %v, want ErrNoResults", i, err)
		}
	}
	if waited.Load() {
		t.Error("a search waited for a slot even though two were free")
	}
	// Serially this would take ≥ 2×(join + 3s); in parallel it's one round.
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Errorf("searches took %s; they don't appear to run in parallel", elapsed)
	}
	nicks := f.seenNicks()
	if len(nicks) != 2 || nicks[0] == nicks[1] {
		t.Errorf("expected two distinct nicks, got %v", nicks)
	}
	waitClosed(t, f)
}

// With every slot busy, a request waits (and says so) rather than failing.
func TestWaitsForFreeSlot(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	p := newTestPool(t, f, 1)

	var wg sync.WaitGroup
	var waits atomic.Int32
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = p.Search(context.Background(), "dune", func() { waits.Add(1) })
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
	waitClosed(t, f)
	if len(p.slots) != 1 {
		t.Errorf("slot not returned to the pool")
	}
}

func TestSearchFailsFastWhenNotAcknowledged(t *testing.T) {
	searchAckTimeout = 300 * time.Millisecond
	t.Cleanup(func() { searchAckTimeout = defaultSearchAckTimeout })

	f := newFakeNetwork(t, answerNothing)
	p := newTestPool(t, f, 1)
	if _, err := p.Search(context.Background(), "dune", nil); !errors.Is(err, ErrNoAck) {
		t.Fatalf("err = %v, want ErrNoAck", err)
	}
	waitClosed(t, f)
}

func TestSearchFailsFastWhenConnectionDrops(t *testing.T) {
	f := newFakeNetwork(t, dropConnection)
	p := newTestPool(t, f, 1)

	start := time.Now()
	if _, err := p.Search(context.Background(), "dune", nil); !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("err = %v, want ErrConnectionLost", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("took %s to notice the dropped connection", elapsed)
	}
	waitClosed(t, f)
}

func TestJoinTimeoutReleasesSlot(t *testing.T) {
	joinTimeout = 500 * time.Millisecond
	t.Cleanup(func() { joinTimeout = defaultJoinTimeout })

	f := newFakeNetwork(t, answerNoResults)
	f.sendNames = false
	p := newTestPool(t, f, 1)
	if _, err := p.Search(context.Background(), "dune", nil); !errors.Is(err, ErrJoinTimeout) {
		t.Fatalf("err = %v, want ErrJoinTimeout", err)
	}
	if len(p.slots) != 1 {
		t.Errorf("slot not returned to the pool")
	}
	waitClosed(t, f)
}

func TestWaitingRequestRespectsContext(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	p := newTestPool(t, f, 1)
	<-p.slots // all slots busy
	defer func() { p.slots <- 1 }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := p.Search(ctx, "dune", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

// Downloads get their own connection too, and its result reaches the caller.
func TestDownloadUsesOwnConnection(t *testing.T) {
	f := newFakeNetwork(t, answerNoResults)
	p := newTestPool(t, f, 1)
	if _, err := p.Download(context.Background(), "!bookbot Frank Herbert - Dune.epub", nil); !errors.Is(err, ErrBadServer) {
		t.Fatalf("err = %v, want ErrBadServer", err)
	}
	waitClosed(t, f)
}
