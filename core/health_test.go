package core

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeIRC is a minimal IRC server for connection-health tests. Every line a
// client sends is forwarded on lines; conns yields each accepted connection.
type fakeIRC struct {
	ln    net.Listener
	conns chan net.Conn
	lines chan string
}

func newFakeIRC(t *testing.T) *fakeIRC {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeIRC{ln: ln, conns: make(chan net.Conn, 8), lines: make(chan string, 64)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.conns <- conn
			go func() {
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					f.lines <- sc.Text()
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeIRC) accept(t *testing.T) net.Conn {
	t.Helper()
	select {
	case c := <-f.conns:
		t.Cleanup(func() { c.Close() })
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("no connection from client")
		return nil
	}
}

// expect waits for a client line with the given prefix, skipping others.
func (f *fakeIRC) expect(t *testing.T, prefix string, within time.Duration) string {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case l := <-f.lines:
			if strings.HasPrefix(l, prefix) {
				return l
			}
		case <-deadline:
			t.Fatalf("client never sent %q", prefix)
			return ""
		}
	}
}

func startClient(t *testing.T, f *fakeIRC, h Handlers, opts ...func(*IrcClient)) *IrcClient {
	t.Helper()
	client := NewIrcClient("tester", "OpenBooks test", t.TempDir())
	for _, o := range opts {
		o(client)
	}
	if err := client.Connect(f.ln.Addr().String(), false); err != nil {
		t.Fatalf("connect: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client.StartReader(ctx, h)
	return client
}

// Registration that finishes after Join's fixed delay must still end with us in
// the channel; otherwise the client is "connected" but every search vanishes.
func TestJoinsChannelOnWelcome(t *testing.T) {
	f := newFakeIRC(t)
	startClient(t, f, Handlers{})
	conn := f.accept(t)

	// Let Join's own (too early) JOIN go by, then finish registration.
	f.expect(t, "JOIN #ebooks", 5*time.Second)
	conn.Write([]byte(":irc.test 001 tester :Welcome\r\n"))
	f.expect(t, "JOIN #ebooks", 5*time.Second)
}

func TestPicksNewNickWhenInUse(t *testing.T) {
	f := newFakeIRC(t)
	startClient(t, f, Handlers{})
	conn := f.accept(t)
	f.expect(t, "NICK tester", 5*time.Second)

	conn.Write([]byte(":irc.test 433 * tester :Nickname is already in use\r\n"))
	if l := f.expect(t, "NICK tester_", 5*time.Second); l == "NICK tester" {
		t.Fatalf("expected an alternate nick, got %q", l)
	}
}

func TestRejoinsWhenNotInChannel(t *testing.T) {
	f := newFakeIRC(t)
	startClient(t, f, Handlers{})
	conn := f.accept(t)
	f.expect(t, "JOIN #ebooks", 5*time.Second)

	conn.Write([]byte(":irc.test 404 tester #ebooks :Cannot send to channel\r\n"))
	f.expect(t, "JOIN #ebooks", 5*time.Second)
}

// A kick is deliberate: we must report it and must NOT rejoin, either directly
// or via the 404 we get when we next try to talk in the channel.
func TestDoesNotRejoinWhenKicked(t *testing.T) {
	f := newFakeIRC(t)
	kicked := make(chan [2]string, 1)
	startClient(t, f, Handlers{Kicked: func(by, reason string) { kicked <- [2]string{by, reason} }})
	conn := f.accept(t)
	f.expect(t, "JOIN #ebooks", 5*time.Second)

	// Someone else being kicked is not our business.
	conn.Write([]byte(":op!o@h KICK #ebooks someoneelse :bye\r\n"))
	conn.Write([]byte(":op!o@h KICK #ebooks tester :bot\r\n"))
	select {
	case got := <-kicked:
		if got != [2]string{"op", "bot"} {
			t.Fatalf("Kicked(%q, %q), want (op, bot)", got[0], got[1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Kicked handler not called")
	}

	conn.Write([]byte(":irc.test 404 tester #ebooks :Cannot send to channel\r\n"))
	deadline := time.After(7 * time.Second)
	for {
		select {
		case l := <-f.lines:
			if strings.HasPrefix(l, "JOIN") {
				t.Fatalf("client rejoined after being kicked: %q", l)
			}
		case <-deadline:
			return
		}
	}
}

// A half-open link (server gone, no FIN/RST) must not wedge the client forever:
// after ReadIdleTimeout of silence it reconnects.
func TestReconnectsAfterSilentLink(t *testing.T) {
	f := newFakeIRC(t)
	startClient(t, f, Handlers{}, func(c *IrcClient) { c.Conn.ReadIdleTimeout = 500 * time.Millisecond })
	f.accept(t) // accepted but never says anything
	f.accept(t) // the client should give up on it and dial again
}

func TestConnectionEventIgnoresChatter(t *testing.T) {
	cases := map[string]bool{
		":irc.test 001 tester :Welcome":                            true,
		":irc.test 433 * tester :Nickname is already in use":       true,
		":op!o@h KICK #ebooks tester :bye":                         true,
		":nick!u@h PRIVMSG #ebooks :!bot Book 001 433 KICK.epub":   false,
		":search!u@h NOTICE tester :Your search has been accepted": false,
		"PING :irc.test": false,
	}
	for line, want := range cases {
		if _, got := connectionEvent(line); got != want {
			t.Errorf("connectionEvent(%q) = %v, want %v", line, got, want)
		}
	}
}

// @Search ignores searches sent right after joining, so Search must hold the
// message until we've been in #ebooks for JoinSettle, and not wait again after.
func TestSearchWaitsUntilSettledInChannel(t *testing.T) {
	old := JoinSettle
	JoinSettle = 600 * time.Millisecond
	t.Cleanup(func() { JoinSettle = old })

	f := newFakeIRC(t)
	client := startClient(t, f, Handlers{})
	conn := f.accept(t)
	f.expect(t, "JOIN #ebooks", 5*time.Second)
	if got := client.SettleRemaining(); got != JoinSettle {
		t.Errorf("SettleRemaining before joining = %s, want %s", got, JoinSettle)
	}

	conn.Write([]byte(":irc.test 353 tester = #ebooks :tester @search\r\n"))
	conn.Write([]byte(":irc.test 366 tester #ebooks :End of /NAMES list.\r\n"))
	// Give the reader a moment to record the join.
	deadline := time.Now().Add(2 * time.Second)
	for client.SettleRemaining() == JoinSettle && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	joined := time.Now()

	go client.Search("search", "dune")
	f.expect(t, "PRIVMSG #ebooks :@search dune", 5*time.Second)
	if gap := time.Since(joined); gap < JoinSettle-100*time.Millisecond {
		t.Errorf("search sent %s after joining, want about %s", gap, JoinSettle)
	}

	start := time.Now()
	client.Search("search", "again")
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Errorf("second search waited %s; should be immediate once settled", took)
	}
	f.expect(t, "PRIVMSG #ebooks :@search again", 5*time.Second)
}
