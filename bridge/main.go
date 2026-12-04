// GoChat Bridge — connects two or more GoChat servers and relays messages
// and files bidirectionally, forming a federated peer-to-peer chat network.
//
// Usage:
//
//	GOCHAT_PEER_SECRET=secret GOCHAT_PEERS=ws://chat1:8080/ws,ws://chat2:8080/ws ./bridge
//	./bridge -secret mysecret -peers ws://chat1:8080/ws,ws://chat2:8080/ws
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hamidabdul1994/go-config-reader/lib/config"
	logger "github.com/hamidabdul1994/go-logger"
)

// Message mirrors the server wire format. MsgID is used for dedup.
type Message struct {
	Type       string    `json:"type"`
	Username   string    `json:"username"`
	Content    string    `json:"content"`
	FileName   string    `json:"fileName,omitempty"`
	FileSize   int64     `json:"fileSize,omitempty"`
	FileToken  string    `json:"fileToken,omitempty"`
	MsgID      string    `json:"msgId,omitempty"`
	PeerOrigin string    `json:"peerOrigin,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
}

// ─── Dedup set ────────────────────────────────────────────────────────────────

type seenSet struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

// markSeen returns true if id was already in the set, false (and stores it) if not.
func (s *seenSet) markSeen(id string) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[id]; ok {
		return true
	}
	s.entries[id] = time.Now()
	return false
}

// cleanup removes entries older than 5 minutes, run as a background goroutine.
func (s *seenSet) cleanup() {
	for range time.NewTicker(2 * time.Minute).C {
		cutoff := time.Now().Add(-5 * time.Minute)
		s.mu.Lock()
		for id, t := range s.entries {
			if t.Before(cutoff) {
				delete(s.entries, id)
			}
		}
		s.mu.Unlock()
	}
}

// ─── Bridge ───────────────────────────────────────────────────────────────────

type Bridge struct {
	servers []*ServerConn
	seen    seenSet
}

func (b *Bridge) forwardToOthers(source *ServerConn, msg Message) {
	for _, dest := range b.servers {
		if dest == source {
			continue
		}
		if msg.Type == "file" {
			go b.replicateFile(source, dest, msg)
		} else {
			dest.send(msg)
		}
	}
}

// replicateFile downloads a file from source and re-uploads it to dest, then
// sends the file message with the new token so dest clients can download it
// directly from their own server without going back to the origin.
func (b *Bridge) replicateFile(source, dest *ServerConn, msg Message) {
	// 1 — download from source
	fileURL := source.httpBase + "/download?token=" + url.QueryEscape(msg.FileToken)
	req, _ := http.NewRequest(http.MethodGet, fileURL, nil)
	req.Header.Set("X-Peer-Secret", source.secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		log.Printf("[bridge] download from %s failed: %v", source.id, err)
		return
	}
	defer resp.Body.Close()

	// 2 — stream it to dest as multipart, without holding it in memory.
	// The destination server enforces its own size limit.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		fw, err := mw.CreateFormFile("file", msg.FileName)
		if err == nil {
			_, err = io.Copy(fw, resp.Body)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()

	upReq, _ := http.NewRequest(http.MethodPost, dest.httpBase+"/upload", pr)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("X-Peer-Secret", dest.secret)
	uploadResp, err := http.DefaultClient.Do(upReq)
	pr.Close()
	if err != nil || uploadResp.StatusCode != http.StatusOK {
		if uploadResp != nil {
			errBody, _ := io.ReadAll(io.LimitReader(uploadResp.Body, 512))
			uploadResp.Body.Close()
			err = fmt.Errorf("%s: %s", uploadResp.Status, strings.TrimSpace(string(errBody)))
		}
		log.Printf("[bridge] upload to %s failed: %v", dest.id, err)
		return
	}
	defer uploadResp.Body.Close()

	var result struct {
		Token    string `json:"token"`
		FileName string `json:"fileName"`
		FileSize int64  `json:"fileSize"`
	}
	if err := json.NewDecoder(uploadResp.Body).Decode(&result); err != nil {
		return
	}

	// 3 — forward file message with dest's own token
	fwd := msg
	fwd.FileToken = result.Token
	fwd.FileSize = result.FileSize
	dest.send(fwd)
	log.Printf("[bridge] replicated %q  %s → %s", msg.FileName, source.id, dest.id)
}

// ─── ServerConn ───────────────────────────────────────────────────────────────

type ServerConn struct {
	id       string // human-friendly, e.g. "chat1.example.com:8080"
	wsURL    string
	httpBase string
	secret   string
	bridge   *Bridge

	mu   sync.Mutex
	conn *websocket.Conn
}

func (sc *ServerConn) dial() error {
	u, err := url.Parse(sc.wsURL)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("username", "[bridge@"+sc.id+"]")
	u.RawQuery = q.Encode()

	// The secret goes in a header, not the URL, so it stays out of access logs.
	conn, _, err := websocket.DefaultDialer.Dial(u.String(), http.Header{"X-Peer-Secret": {sc.secret}})
	if err != nil {
		return err
	}
	sc.mu.Lock()
	sc.conn = conn
	sc.mu.Unlock()
	return nil
}

func (sc *ServerConn) readLoop() {
	for {
		_, raw, err := sc.conn.ReadMessage()
		if err != nil {
			log.Printf("[%s] read error: %v", sc.id, err)
			return
		}

		// Server may batch multiple JSON frames separated by newlines.
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var msg Message
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				continue
			}

			// Only forward user-visible messages.
			if msg.Type != "text" && msg.Type != "file" {
				continue
			}

			// Dedup: the same MsgID echoes back after we forward it to this server.
			if sc.bridge.seen.markSeen(msg.MsgID) {
				continue
			}

			// Tag with the originating server so the UI can show "via chat1".
			if msg.PeerOrigin == "" {
				msg.PeerOrigin = sc.id
			}

			sc.bridge.forwardToOthers(sc, msg)
		}
	}
}

func (sc *ServerConn) run() {
	for {
		log.Printf("[%s] connecting…", sc.id)
		if err := sc.dial(); err != nil {
			log.Printf("[%s] connect failed: %v — retry in 5 s", sc.id, err)
			time.Sleep(5 * time.Second)
			continue
		}
		log.Printf("[%s] connected", sc.id)
		sc.readLoop()
		log.Printf("[%s] disconnected — retry in 5 s", sc.id)
		time.Sleep(5 * time.Second)
	}
}

func (sc *ServerConn) send(msg Message) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.conn == nil {
		return
	}
	if err := sc.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		log.Printf("[%s] send error: %v", sc.id, err)
	}
}

// wsToHTTP converts ws://host:port/path → http://host:port
func wsToHTTP(wsURL string) string {
	s := strings.Replace(wsURL, "wss://", "https://", 1)
	s = strings.Replace(s, "ws://", "http://", 1)
	u, err := url.Parse(s)
	if err != nil {
		return s
	}
	u.Path = ""
	u.RawQuery = ""
	return u.String()
}

// ─── Main ─────────────────────────────────────────────────────────────────────

// BridgeConfig is read with go-config-reader: flag > env > config file.
type BridgeConfig struct {
	Peers    []string `config:"peers" env:"GOCHAT_PEERS" flag:"peers" required:"true" usage:"comma-separated WS URLs, e.g. ws://chat1:8080/ws,ws://chat2:8080/ws"`
	Secret   string   `config:"secret" env:"GOCHAT_PEER_SECRET" flag:"secret" required:"true" usage:"shared secret, must match GOCHAT_PEER_SECRET on every server"`
	LogLevel string   `config:"log_level" env:"GOCHAT_LOG_LEVEL" flag:"log-level" default:"info" usage:"debug | info | warn | error"`
}

func main() {
	var cfg BridgeConfig
	if _, err := config.Load(&cfg, config.Options{}); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	// Masking logger; existing log.Printf calls are routed through it.
	lg := logger.New(logger.Options{Level: cfg.LogLevel, Secrets: []string{cfg.Secret}})
	logger.SetDefault(lg)
	lg.RedirectStdLog()

	bridge := &Bridge{
		seen: seenSet{entries: make(map[string]time.Time)},
	}

	for _, raw := range cfg.Peers {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			log.Fatalf("Invalid peer URL %q: %v", raw, err)
		}
		sc := &ServerConn{
			id:       u.Host,
			wsURL:    raw,
			httpBase: wsToHTTP(raw),
			secret:   cfg.Secret,
			bridge:   bridge,
		}
		bridge.servers = append(bridge.servers, sc)
	}

	if len(bridge.servers) < 2 {
		log.Fatal("At least 2 peer servers are required.")
	}

	log.Printf("GoChat Bridge — federating %d servers:", len(bridge.servers))
	for _, s := range bridge.servers {
		log.Printf("  • %s  (%s)", s.id, s.wsURL)
	}

	go bridge.seen.cleanup()

	var wg sync.WaitGroup
	for _, sc := range bridge.servers {
		wg.Add(1)
		go func(s *ServerConn) {
			defer wg.Done()
			s.run()
		}(sc)
	}
	wg.Wait()
}
