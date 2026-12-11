package main

// Settings, read with github.com/hamidabdul1994/go-config-reader.
//
// Precedence: command-line flag > environment variable > config file > default.
// Config file: -config path, or CONFIG_FILE env (see config.example.yaml).
// Run `./chat -help` to list every setting.

import (
	"errors"
	"flag"
	"os"

	"github.com/hamidabdul1994/go-config-reader/lib/config"
)

type Config struct {
	Server struct {
		Addr        string `config:"addr" env:"GOCHAT_ADDR" flag:"addr" default:"0.0.0.0:8080" usage:"listen address"`
		StaticDir   string `config:"static_dir" env:"GOCHAT_STATIC_DIR" default:"./static" usage:"web UI directory"`
		MaxUploadMB int64  `config:"max_upload_mb" env:"GOCHAT_MAX_UPLOAD_MB" flag:"max-upload-mb" default:"2048" usage:"largest accepted upload, MB"`
		TrustProxy  bool   `config:"trust_proxy" env:"GOCHAT_TRUST_PROXY" flag:"trust-proxy" usage:"behind a reverse proxy: take client IP from X-Forwarded-For and host from X-Forwarded-Host"`
		// Extra browser origins allowed to open the WebSocket, comma-separated,
		// e.g. "https://chat.example.com,chat.example.org". The page's own host
		// is always allowed.
		AllowedOrigins string `config:"allowed_origins" env:"GOCHAT_ALLOWED_ORIGINS" flag:"allowed-origins" usage:"extra origins allowed to open /ws, comma-separated (e.g. https://chat.example.com)"`
	} `config:"server"`

	Database struct {
		Path string `config:"path" env:"GOCHAT_DB" flag:"db" default:"data/gochat.db" usage:"SQLite database file"`
	} `config:"database"`

	Admin struct {
		User     string `config:"user" env:"GOCHAT_ADMIN_USER" default:"admin" usage:"first admin username (created on an empty DB)"`
		Password string `config:"password" env:"GOCHAT_ADMIN_PASSWORD" usage:"first admin password; random if unset"`
	} `config:"admin"`

	Federation struct {
		PeerSecret string `config:"peer_secret" env:"GOCHAT_PEER_SECRET" usage:"shared secret for bridges; empty disables federation"`
	} `config:"federation"`

	// WebRTC calls. STUN lets browsers find their public address; a TURN server
	// (e.g. the self-hosted coturn in docker-compose.yml) relays media when a
	// direct connection is impossible (mobile data, strict NAT, firewalls).
	RTC struct {
		StunURLs     string `config:"stun_urls" env:"GOCHAT_STUN_URLS" usage:"STUN servers for calls, comma-separated (e.g. your coturn: stun:turn.example.com:3478). Empty: no STUN, calls only connect on the same network unless TURN is set"`
		TurnURLs     string `config:"turn_urls" env:"GOCHAT_TURN_URLS" usage:"TURN servers for calls, comma-separated (e.g. turn:turn.example.com:3478?transport=udp)"`
		TurnSecret   string `config:"turn_secret" env:"GOCHAT_TURN_SECRET" usage:"coturn static-auth-secret: GoChat hands each user short-lived TURN credentials (recommended)"`
		TurnTTL      int    `config:"turn_ttl_hours" env:"GOCHAT_TURN_TTL_HOURS" default:"12" usage:"lifetime of generated TURN credentials, hours"`
		TurnUsername string `config:"turn_username" env:"GOCHAT_TURN_USERNAME" usage:"fixed TURN username (only if turn_secret is not set)"`
		TurnPassword string `config:"turn_password" env:"GOCHAT_TURN_PASSWORD" usage:"fixed TURN password (only if turn_secret is not set)"`
		RelayOnly    bool   `config:"relay_only" env:"GOCHAT_RELAY_ONLY" usage:"send all call media through TURN, so users never see each other's IP address"`
	} `config:"rtc"`

	Log struct {
		Level  string `config:"level" env:"GOCHAT_LOG_LEVEL" flag:"log-level" default:"info" usage:"debug | info | warn | error"`
		Format string `config:"format" env:"GOCHAT_LOG_FORMAT" flag:"log-format" default:"text" usage:"text | json"`
	} `config:"log"`
}

var cfg Config

func loadConfig() (*config.Result, error) {
	res, err := config.Load(&cfg, config.Options{})
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	return res, err
}
