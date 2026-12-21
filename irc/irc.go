package irc

import (
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"
)

var errNotConnected = errors.New("irc: not connected")

// dialTimeout bounds how long we wait to establish the IRC connection.
const dialTimeout = 30 * time.Second

// keepAlive enables TCP keepalive probes so an idle connection stays open
// through NAT/firewall mappings and a dead peer surfaces instead of leaving us
// blocked forever on a read.
const keepAlive = 30 * time.Second

// DefaultReadIdleTimeout is the longest we'll wait for *any* line from the IRC server
// before treating the link as dead. A healthy server talks constantly — it
// PINGs idle clients every couple of minutes and #ebooks is busy — so a long
// silence means the connection is half-open (e.g. the server already dropped us
// but no FIN/RST reached us). Hitting the deadline makes the reader return, which
// triggers core's auto-reconnect instead of leaving the client silently wedged.
const DefaultReadIdleTimeout = 5 * time.Minute

// Conn represents an IRC connection to a server
type Conn struct {
	net.Conn
	channel  string
	Username string
	realname string

	// ReadIdleTimeout overrides DefaultReadIdleTimeout for this connection;
	// zero disables the watchdog. Set it before the reader starts.
	ReadIdleTimeout time.Duration

	// mu guards the socket, nick and channel: auto-reconnect swaps the socket
	// in Connect while other goroutines (PONGs, searches) are writing to it.
	mu sync.RWMutex
}

// sock returns the current socket under the lock (nil if never connected).
func (i *Conn) sock() net.Conn {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.Conn
}

// Write sends raw bytes on the current socket.
func (i *Conn) Write(p []byte) (int, error) {
	c := i.sock()
	if c == nil {
		return 0, errNotConnected
	}
	return c.Write(p)
}

// Close closes the current socket.
func (i *Conn) Close() error {
	c := i.sock()
	if c == nil {
		return nil
	}
	return c.Close()
}

// CurrentNick returns the nick we're currently using.
func (i *Conn) CurrentNick() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.Username
}

// SetNick records the nick to register with on the next Connect, without
// sending anything.
func (i *Conn) SetNick(nick string) {
	i.mu.Lock()
	i.Username = nick
	i.mu.Unlock()
}

// New creates a new IRC connection to the server using the supplied username and realname
func New(username, realname string) *Conn {
	irc := &Conn{
		channel:         "",
		Username:        username,
		realname:        realname,
		ReadIdleTimeout: DefaultReadIdleTimeout,
	}

	return irc
}

// Connect connects to the given server at port 6667
func (i *Conn) Connect(address string, enableTLS bool) error {
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: keepAlive,
	}

	var conn net.Conn
	var err error
	if enableTLS {
		conn, err = tls.DialWithDialer(dialer, "tcp", address, &tls.Config{InsecureSkipVerify: true})
	} else {
		conn, err = dialer.Dial("tcp", address)
	}

	if err != nil {
		return err
	}

	i.mu.Lock()
	i.Conn = conn
	username := i.Username
	i.mu.Unlock()

	user := "USER " + username + " 0 * :" + username + "\r\n"
	nick := "NICK " + username + "\r\n"

	i.Write([]byte(user))
	i.Write([]byte(nick))
	return nil
}

// Disconnect closes connection to the IRC server
// Read implements io.Reader for the IRC line scanner. It refreshes the idle
// deadline before every read so a silent, half-open link surfaces as an error
// (and a reconnect) rather than blocking forever.
func (i *Conn) Read(p []byte) (int, error) {
	c := i.sock()
	if c == nil {
		return 0, errNotConnected
	}
	if i.ReadIdleTimeout > 0 {
		if err := c.SetReadDeadline(time.Now().Add(i.ReadIdleTimeout)); err != nil {
			return 0, err
		}
	}
	return c.Read(p)
}

// Nick changes our nickname (e.g. after the server rejects the current one as
// already in use).
func (i *Conn) Nick(nick string) {
	if !i.IsConnected() {
		return
	}
	i.SetNick(nick)
	i.Write([]byte("NICK " + nick + "\r\n"))
}

func (i *Conn) Disconnect() {
	if !i.IsConnected() {
		return
	}
	i.Write([]byte("QUIT :Goodbye\r\n"))
	i.Close()
}

// SendMessage sends the given message string to the connected IRC server
func (i *Conn) SendMessage(message string) {
	if !i.IsConnected() {
		return
	}
	i.mu.RLock()
	channel := i.channel
	i.mu.RUnlock()
	i.Write([]byte("PRIVMSG #" + channel + " :" + message + "\r\n"))
}

// SendNotice sends a notice message to the specified user
func (i *Conn) SendNotice(user string, message string) {
	if !i.IsConnected() {
		return
	}
	i.Write([]byte("NOTICE " + user + " :" + message + "\r\n"))
}

// JoinChannel joins the channel given by channel string
func (i *Conn) JoinChannel(channel string) {
	if !i.IsConnected() {
		return
	}
	i.mu.Lock()
	i.channel = channel
	i.mu.Unlock()
	i.Write([]byte("JOIN #" + channel + "\r\n"))
}

// GetUsers sends a NAMES request to the IRC server
func (i *Conn) GetUsers(channel string) {
	if !i.IsConnected() {
		return
	}
	i.Write([]byte("NAMES #" + channel + "\r\n"))
}

// Pong sends a Pong message to the server, often used after a PING request
func (i *Conn) Pong(server string) {
	if !i.IsConnected() {
		return
	}
	i.Write([]byte("PONG " + server + "\r\n"))
}

// IsConnected returns true if the IRC connection is not null
func (i *Conn) IsConnected() bool {
	return i.sock() != nil
}
