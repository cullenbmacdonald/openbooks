package discord

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeSearchServer accepts IRC connections and, for every search PRIVMSG it
// sees, calls onSearch with the connection.
func fakeSearchServer(t *testing.T, onSearch func(net.Conn)) (addr string, accepts chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	accepts = make(chan net.Conn, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepts <- conn
			go func(c net.Conn) {
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					if strings.HasPrefix(sc.Text(), "PRIVMSG #ebooks :@search") && onSearch != nil {
						onSearch(c)
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), accepts
}

func newTestBroker(t *testing.T, addr string) *Broker {
	t.Helper()
	b, err := NewBroker(Config{
		DownloadDir: t.TempDir(),
		UserName:    "tester-bot",
		Server:      addr,
		SearchBot:   "search",
		Version:     "OpenBooks test",
	})
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.Disconnect() })
	b.Start(ctx)
	time.Sleep(2500 * time.Millisecond) // let Join's JOIN go out
	return b
}

// If the search bot never even acknowledges a query, the link is broken: the
// broker should fail fast and reset the connection instead of waiting out the
// full search timeout (which is what left the bot wedged until a restart).
func TestSearchResetsUnresponsiveLink(t *testing.T) {
	searchAckTimeout = 500 * time.Millisecond
	t.Cleanup(func() { searchAckTimeout = defaultSearchAckTimeout })

	addr, accepts := fakeSearchServer(t, nil) // never answers
	b := newTestBroker(t, addr)
	<-accepts

	_, err := b.Search(context.Background(), "dune")
	if !errors.Is(err, ErrUnhealthy) {
		t.Fatalf("Search error = %v, want ErrUnhealthy", err)
	}
	select {
	case c := <-accepts:
		c.Close()
	case <-time.After(15 * time.Second):
		t.Fatal("broker did not reconnect after an unacknowledged search")
	}
}

// An acknowledged search is healthy even if results take longer than the ack
// timeout; the broker must keep waiting rather than resetting.
func TestAcknowledgedSearchIsNotReset(t *testing.T) {
	searchAckTimeout = 300 * time.Millisecond
	t.Cleanup(func() { searchAckTimeout = defaultSearchAckTimeout })

	addr, accepts := fakeSearchServer(t, func(c net.Conn) {
		c.Write([]byte(":search!s@h NOTICE tester-bot :Your search for \"dune\" has been accepted. Searching...\r\n"))
		time.Sleep(1 * time.Second) // slower than the ack timeout
		c.Write([]byte(":search!s@h NOTICE tester-bot :Sorry, your search for \"dune\" returned no matches.\r\n"))
	})
	b := newTestBroker(t, addr)
	<-accepts

	_, err := b.Search(context.Background(), "dune")
	if !errors.Is(err, ErrNoResults) {
		t.Fatalf("Search error = %v, want ErrNoResults", err)
	}
	select {
	case <-accepts:
		t.Fatal("broker reconnected even though the search was acknowledged")
	default:
	}
}

// A request stuck behind another must give up when its context ends instead of
// queueing forever.
func TestQueuedRequestRespectsContext(t *testing.T) {
	addr, accepts := fakeSearchServer(t, nil)
	b := newTestBroker(t, addr)
	<-accepts

	b.opSem <- struct{}{} // simulate an operation in progress
	defer func() { <-b.opSem }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := b.Search(ctx, "dune"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Search error = %v, want context.DeadlineExceeded", err)
	}
}
