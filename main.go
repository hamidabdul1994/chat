package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	MsgTypeText   = "text"
	MsgTypeFile   = "file"
	MsgTypeSystem = "system"

	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = (pongWait * 9) / 10
	maxMsgSize = 512 * 1024
	maxHistory = 100
)

// maxUploadBytes is the largest accepted upload. Default 2 GB; override with
// GOCHAT_MAX_UPLOAD_MB (e.g. GOCHAT_MAX_UPLOAD_MB=5120 for 5 GB).
var maxUploadBytes int64 = 2048 << 20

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

type Hub struct {
	clients    map[*Client]bool
	broadcast  chan Message
	register   chan *Client
	unregister chan *Client
	filesMu    sync.RWMutex
	files      map[string]string
	history    []Message
}

func newHub() *Hub {
	return &Hub{
		clients:    make(map[*Client]bool),
		broadcast:  make(chan Message, 256),
		register:   make(chan *Client),
		unregister: make(chan *Client),
		files:      make(map[string]string),
		history:    make([]Message, 0, maxHistory),
	}
}

func (h *Hub) run() {
	for {
		select {
		case client := <-h.register:
			h.clients[client] = true
			h.sendHistory(client)
			if !client.isPeer {
				h.fanout(Message{
					Type:      MsgTypeSystem,
					Content:   fmt.Sprintf("%s joined the chat", client.username),
					Timestamp: time.Now(),
				})
			}

		case client := <-h.unregister:
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.send)
			}
			if !client.isPeer {
				h.fanout(Message{
					Type:      MsgTypeSystem,
					Content:   fmt.Sprintf("%s left the chat", client.username),
					Timestamp: time.Now(),
				})
			}

		case msg := <-h.broadcast:
			if msg.Type != MsgTypeSystem {
				h.history = append(h.history, msg)
				if len(h.history) > maxHistory {
					h.history = h.history[1:]
				}
			}
			h.fanout(msg)
		}
	}
}

// sendHistory delivers the message buffer to a freshly connected browser client.
// Peer (bridge) connections skip history — they have their own server's history.
func (h *Hub) sendHistory(c *Client) {
	if c.isPeer || len(h.history) == 0 {
		return
	}
	type histBatch struct {
		Type     string    `json:"type"`
		Messages []Message `json:"messages"`
	}
	data, err := json.Marshal(histBatch{Type: "history", Messages: h.history})
	if err != nil {
		return
	}
	select {
	case c.send <- data:
	default:
	}
}

func (h *Hub) fanout(msg Message) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	for c := range h.clients {
		select {
		case c.send <- data:
		default:
			close(c.send)
			delete(h.clients, c)
		}
	}
}

func (h *Hub) saveFileToken(path string) string {
	token := generateToken()
	h.filesMu.Lock()
	h.files[token] = path
	h.filesMu.Unlock()
	return token
}

func generateToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ─── WebSocket client ─────────────────────────────────────────────────────────

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

type Client struct {
	hub      *Hub
	conn     *websocket.Conn
	send     chan []byte
	username string
	isLocal  bool // browser opened the page via localhost
	isPeer   bool // trusted bridge connection; may set username + preserve MsgID
}

// isLocalOrigin checks the browser Origin header rather than the TCP address
// so the test works correctly inside Docker (where all connections share the
// Docker bridge gateway IP).
func isLocalOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func (c *Client) readPump() {
	defer func() {
		c.hub.unregister <- c
		c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMsgSize)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("ws read: %v", err)
			}
			break
		}

		var msg Message
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}

		// Peer bridges supply the original sender's username; regular browser
		// clients always get their WS-handshake username so they can't spoof.
		if !c.isPeer || msg.Username == "" {
			msg.Username = c.username
		}
		msg.Timestamp = time.Now()
		// Peers forward the original MsgID for loop-dedup; assign a fresh one
		// to messages that originate here.
		if msg.MsgID == "" {
			msg.MsgID = generateToken()
		}

		switch msg.Type {
		case MsgTypeText:
			if strings.TrimSpace(msg.Content) != "" {
				c.hub.broadcast <- msg
			}

		case MsgTypeFile:
			c.hub.filesMu.RLock()
			_, ok := c.hub.files[msg.FileToken]
			c.hub.filesMu.RUnlock()
			if !ok {
				c.sendSysMsg("File token not found — please re-share the file.")
				continue
			}
			c.hub.broadcast <- msg

		case "server_file":
			if !c.isLocal {
				c.sendSysMsg("Server path sharing is only available when connected via localhost.")
				continue
			}
			path := translatePath(strings.TrimSpace(msg.Content))
			info, err := os.Stat(path)
			if err != nil {
				c.sendSysMsg(fmt.Sprintf("File not found on server: %s", msg.Content))
				continue
			}
			if info.IsDir() {
				c.sendSysMsg("That path is a directory, not a file.")
				continue
			}
			token := c.hub.saveFileToken(path)
			c.hub.broadcast <- Message{
				Type:      MsgTypeFile,
				Username:  c.username,
				FileName:  filepath.Base(path),
				FileSize:  info.Size(),
				FileToken: token,
				MsgID:     generateToken(),
				Timestamp: time.Now(),
			}
		}
	}
}

func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case data, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			w, err := c.conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			w.Write(data)
			n := len(c.send)
			for i := 0; i < n; i++ {
				w.Write([]byte("\n"))
				w.Write(<-c.send)
			}
			if err := w.Close(); err != nil {
				return
			}

		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *Client) sendSysMsg(text string) {
	msg := Message{Type: MsgTypeSystem, Content: "⚠️ " + text, Timestamp: time.Now()}
	data, _ := json.Marshal(msg)
	select {
	case c.send <- data:
	default:
	}
}

// translatePath maps Windows paths (C:\...) to Docker-mounted paths (/c/...).
func translatePath(p string) string {
	if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		drive := strings.ToLower(string(p[0]))
		rest := strings.ReplaceAll(p[3:], "\\", "/")
		return "/" + drive + "/" + rest
	}
	return strings.ReplaceAll(p, "\\", "/")
}

// ─── HTTP handlers ────────────────────────────────────────────────────────────

func wsHandler(hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A valid peer_secret in the query promotes this connection to a trusted
		// bridge. Set GOCHAT_PEER_SECRET on the server to enable federation.
		peerSecret := os.Getenv("GOCHAT_PEER_SECRET")
		isPeer := peerSecret != "" && r.URL.Query().Get("peer_secret") == peerSecret

		username := strings.TrimSpace(r.URL.Query().Get("username"))
		if username == "" {
			username = "Anonymous"
		}
		local := isLocalOrigin(r)

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Println("upgrade:", err)
			return
		}
		client := &Client{
			hub:      hub,
			conn:     conn,
			send:     make(chan []byte, 512),
			username: username,
			isLocal:  local,
			isPeer:   isPeer,
		}

		// Browser clients need session_info to configure their UI.
		// Bridge connections skip it.
		if !isPeer {
			if info, err := json.Marshal(map[string]any{
				"type":    "session_info",
				"isLocal": local,
			}); err == nil {
				client.send <- info
			}
		}

		hub.register <- client
		go client.writePump()
		go client.readPump()
	}
}

var uploadTmpDir string

func uploadHandler(hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)

		// Stream the multipart body straight to disk instead of using
		// ParseMultipartForm, which spools the whole file to a temp file first
		// (doubling disk use and time for large uploads).
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "expected multipart/form-data", http.StatusBadRequest)
			return
		}

		var part *multipart.Part
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				http.Error(w, "missing 'file' field", http.StatusBadRequest)
				return
			}
			if err != nil {
				uploadErr(w, err)
				return
			}
			if p.FormName() == "file" && p.FileName() != "" {
				part = p
				break
			}
			p.Close()
		}
		defer part.Close()

		origName := part.FileName()
		token := generateToken()
		safeName := filepath.Base(filepath.Clean(origName))
		destPath := filepath.Join(uploadTmpDir, token+"_"+safeName)

		dest, err := os.Create(destPath)
		if err != nil {
			http.Error(w, "cannot create destination file", http.StatusInternalServerError)
			return
		}

		written, err := io.Copy(dest, part)
		closeErr := dest.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(destPath)
			uploadErr(w, err)
			return
		}

		hub.filesMu.Lock()
		hub.files[token] = destPath
		hub.filesMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"token":    token,
			"fileName": origName,
			"fileSize": written,
		})
	}
}

func uploadErr(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		http.Error(w, fmt.Sprintf("file too large (max %d MB)", maxUploadBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}
	log.Printf("upload: %v", err)
	http.Error(w, "upload failed", http.StatusInternalServerError)
}

func downloadHandler(hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.URL.Query().Get("token")
		if token == "" {
			http.Error(w, "missing token", http.StatusBadRequest)
			return
		}

		hub.filesMu.RLock()
		filePath, ok := hub.files[token]
		hub.filesMu.RUnlock()

		if !ok {
			http.Error(w, "file not found or token expired", http.StatusNotFound)
			return
		}

		f, err := os.Open(filePath)
		if err != nil {
			http.Error(w, "cannot open file", http.StatusInternalServerError)
			return
		}
		defer f.Close()

		info, _ := f.Stat()
		ext := filepath.Ext(filePath)
		mimeType := mime.TypeByExtension(ext)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, filepath.Base(filePath)))
		w.Header().Set("Content-Type", mimeType)
		if info != nil {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size()))
		}
		io.Copy(w, f)
	}
}

// ─── Main ─────────────────────────────────────────────────────────────────────

func main() {
	var err error
	if v := os.Getenv("GOCHAT_MAX_UPLOAD_MB"); v != "" {
		mb, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil || mb <= 0 {
			log.Fatalf("invalid GOCHAT_MAX_UPLOAD_MB %q", v)
		}
		maxUploadBytes = mb << 20
	}
	log.Printf("Max upload size: %d MB", maxUploadBytes>>20)

	uploadTmpDir = filepath.Join(os.TempDir(), "gochat-uploads")
	if err = os.MkdirAll(uploadTmpDir, 0o755); err != nil {
		log.Fatal("cannot create upload dir:", err)
	}
	log.Printf("Uploads stored in: %s", uploadTmpDir)

	hub := newHub()
	go hub.run()

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub))
	mux.HandleFunc("/upload", uploadHandler(hub)) // single-request upload (used by the bridge)
	chunks := newChunkStore()
	mux.HandleFunc("/upload/init", chunks.initHandler)
	mux.HandleFunc("/upload/chunk", chunks.chunkHandler)
	mux.HandleFunc("/upload/status", chunks.statusHandler)
	mux.HandleFunc("/upload/complete", chunks.completeHandler(hub))
	mux.HandleFunc("/download", downloadHandler(hub))
	mux.Handle("/", http.FileServer(http.Dir("./static")))

	addr := ":8080"
	log.Printf("GoChat running → http://localhost%s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
