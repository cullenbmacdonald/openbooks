package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/evan-buss/openbooks/discord"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/rs/cors"
)

type server struct {
	// Shared app configuration
	config *Config

	// Shared data
	repository *Repository

	// Registered clients.
	clients map[uuid.UUID]*Client

	// Register requests from the clients.
	register chan *Client

	// Unregister requests from clients.
	unregister chan *Client

	log *log.Logger

	// Mutex to guard the lastSearch timestamp
	lastSearchMutex sync.Mutex

	// The time the last search was performed. Used to rate limit searches.
	lastSearch time.Time
}

// Config contains settings for server
type Config struct {
	Log                     bool
	Port                    string
	UserName                string
	Persist                 bool
	DownloadDir             string
	Basepath                string
	Server                  string
	EnableTLS               bool
	SearchTimeout           time.Duration
	SearchBot               string
	DisableBrowserDownloads bool
	UserAgent               string

	// Discord bot (optional). When both DiscordToken and DiscordGuildID are
	// set, a Discord bot runs alongside the web server.
	DiscordToken   string
	DiscordGuildID string
	// DiscordNick is the Discord bot's IRC nick. It must differ from UserName
	// (the web server's nick) and shouldn't look like a bot.
	DiscordNick string
	Debug       bool
}

func New(config Config) *server {
	return &server{
		repository: NewRepository(),
		config:     &config,
		register:   make(chan *Client),
		unregister: make(chan *Client),
		clients:    make(map[uuid.UUID]*Client),
		log:        log.New(os.Stdout, "SERVER: ", log.LstdFlags|log.Lmsgprefix),
	}
}

// Start instantiates the web server and opens the browser
func Start(config Config) {
	createBooksDirectory(config)
	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(middleware.RealIP)
	router.Use(middleware.Recoverer)

	corsConfig := cors.Options{
		AllowCredentials: true,
		AllowedOrigins:   []string{"http://127.0.0.1:5173"},
		AllowedHeaders:   []string{"*"},
		AllowedMethods:   []string{"GET", "DELETE"},
	}
	router.Use(cors.New(corsConfig).Handler)

	server := New(config)
	routes := server.registerRoutes()

	ctx, cancel := context.WithCancel(context.Background())
	go server.startClientHub(ctx)
	server.startDiscordBot(ctx)
	server.registerGracefulShutdown(cancel)
	router.Mount(config.Basepath, routes)

	server.log.Printf("Base Path: %s\n", config.Basepath)
	server.log.Printf("OpenBooks is listening on port %v", config.Port)
	server.log.Printf("Download Directory: %s\n", config.DownloadDir)
	server.log.Printf("Open http://localhost:%v%s in your browser.", config.Port, config.Basepath)
	server.log.Fatal(http.ListenAndServe(":"+config.Port, router))
}

// The client hub is to be run in a goroutine and handles management of
// websocket client registrations.
func (server *server) startClientHub(ctx context.Context) {
	for {
		select {
		case client := <-server.register:
			server.clients[client.uuid] = client
		case client := <-server.unregister:
			if _, ok := server.clients[client.uuid]; ok {
				client.cancel()
				close(client.send)
				delete(server.clients, client.uuid)
			}
		case <-ctx.Done():
			for _, client := range server.clients {
				client.cancel()
				close(client.send)
				delete(server.clients, client.uuid)
			}
			return
		}
	}
}

func (server *server) registerGracefulShutdown(cancel context.CancelFunc) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-c
		server.log.Println("Graceful shutdown.")
		// Close the shutdown channel. Triggering all reader/writer WS handlers to close.
		cancel()
		time.Sleep(time.Second)
		os.Exit(0)
	}()
}

// startDiscordBot launches the Discord bot alongside the web server when a
// token and guild are configured. It uses its own IRC nick (--discord-nick) so it
// doesn't collide with the web server's per-browser connections, and shares the
// same download directory and search rate limit. Don't put "bot" in the nick:
// #ebooks ops kick clients that advertise themselves as bots.
func (server *server) startDiscordBot(ctx context.Context) {
	cfg := server.config
	if cfg.DiscordToken == "" || cfg.DiscordGuildID == "" {
		return
	}

	discordCfg := discord.Config{
		Token:       cfg.DiscordToken,
		GuildID:     cfg.DiscordGuildID,
		DownloadDir: cfg.DownloadDir,
		RateLimit:   cfg.SearchTimeout,
		Debug:       cfg.Debug,
		Log:         cfg.Log,
		Nick:        discordNick(cfg.DiscordNick, cfg.UserName),
		Server:      cfg.Server,
		EnableTLS:   cfg.EnableTLS,
		SearchBot:   cfg.SearchBot,
		Version:     cfg.UserAgent,
	}

	// Run the bot under a supervisor: if it fails (e.g. IRC or Discord was
	// unreachable when the container started), retry with backoff instead of
	// leaving the web server up and the bot silently dead until a restart.
	go func() {
		const (
			minBackoff = 10 * time.Second
			maxBackoff = 5 * time.Minute
		)
		backoff := minBackoff
		for {
			started := time.Now()
			err := discord.Run(ctx, discordCfg)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("exited unexpectedly")
			}
			// A run that stayed up a while was healthy; start backoff over.
			if time.Since(started) > maxBackoff {
				backoff = minBackoff
			}
			server.log.Printf("Discord bot stopped: %v (restarting in %s)", err, backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}()
}

func createBooksDirectory(config Config) {
	err := os.MkdirAll(filepath.Join(config.DownloadDir, "books"), os.FileMode(0755))
	if err != nil {
		panic(err)
	}
}

// discordNick returns the Discord bot's IRC nick, making sure it can't collide
// with the web server's own nick.
func discordNick(nick, webNick string) string {
	nick = strings.TrimSpace(nick)
	if nick == "" {
		nick = "ianedwards"
	}
	if strings.EqualFold(nick, webNick) {
		alt := nick + "_"
		log.Printf("Discord nick %q is the same as the web server's --name; using %q", nick, alt)
		return alt
	}
	return nick
}
