package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	logger "github.com/hamidabdul1994/go-logger"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	MsgTypeText   = "text"
	MsgTypeFile   = "file"
	MsgTypeSystem = "system"
	MsgTypeCall   = "call" // WebRTC call signalling, relayed between two DM users

	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = (pongWait * 9) / 10
	maxMsgSize = 512 * 1024
	maxHistory = 100
)

// maxUploadBytes is the largest accepted upload, from server.max_upload_mb
// (GOCHAT_MAX_UPLOAD_MB). Default 2 GB.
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
	To         string    `json:"to,omitempty"`      // DM recipient username
	GroupID    int64     `json:"groupId,omitempty"` // group chat id
	DBID       int64     `json:"id,omitempty"`      // row id (history paging)
	Timestamp  time.Time `json:"timestamp"`

	// Video call signalling (type "call"); never stored or federated.
	Call   string          `json:"call,omitempty"`   // invite|accept|reject|busy|offer|answer|ice|state|end|unavailable
	CallID string          `json:"callId,omitempty"` // chosen by the caller
	Data   json.RawMessage `json:"data,omitempty"`   // SDP or ICE candidate
	ConnID string          `json:"connId,omitempty"` // sending connection, set by the server

	// recipients limits delivery to these (lower-cased) usernames. nil means
	// the public lobby: everyone, including federation peers.
	recipients map[string]bool
}

type Hub struct {
	clients    map[*Client]bool
	broadcast  chan Message
	register   chan *Client
	unregister chan *Client
	ops        chan func() // run arbitrary work on the hub goroutine
	filesMu    sync.RWMutex
	files      map[string]string
	history    []Message
	store      *Store
}

func newHub(store *Store) *Hub {
	return &Hub{
		clients:    make(map[*Client]bool),
		broadcast:  make(chan Message, 256),
		register:   make(chan *Client),
		unregister: make(chan *Client),
		ops:        make(chan func(), 64),
		files:      make(map[string]string),
		history:    make([]Message, 0, maxHistory),
		store:      store,
	}
}

// do runs f on the hub goroutine and waits for it (safe access to h.clients).
func (h *Hub) do(f func()) {
	done := make(chan struct{})
	h.ops <- func() { f(); close(done) }
	<-done
}

func (h *Hub) onlineUsers() map[string]bool {
	out := map[string]bool{}
	h.do(func() {
		for c := range h.clients {
			if !c.isPeer {
				out[strings.ToLower(c.username)] = true
			}
		}
	})
	return out
}

// notifyAdmins pushes a JSON event to every connected admin.
func (h *Hub) notifyAdmins(v any) {
	data, _ := json.Marshal(v)
	h.ops <- func() {
		for c := range h.clients {
			if c.isAdmin {
				select {
				case c.send <- data:
				default:
				}
			}
		}
	}
}

// groupSystem sends a system line to the online members of a group.
func (h *Hub) groupSystem(groupID int64, text string) {
	members, err := h.store.GroupMemberNames(groupID)
	if err != nil {
		return
	}
	h.broadcast <- Message{Type: MsgTypeSystem, Content: text, GroupID: groupID, Timestamp: time.Now(), recipients: members}
}

// kickUser closes every connection of a user (e.g. after an admin disables them).
func (h *Hub) kickUser(username, reason string) {
	data, _ := json.Marshal(map[string]string{"type": "kicked", "content": reason})
	h.ops <- func() {
		for c := range h.clients {
			if !c.isPeer && strings.EqualFold(c.username, username) {
				select {
				case c.send <- data:
				default:
				}
				go func(c *Client) {
					time.Sleep(300 * time.Millisecond)
					c.conn.Close()
				}(c)
			}
		}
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
			if client.userID != 0 {
				go func(c *Client) {
					h.store.LogEvent(c.userID, c.username, "disconnect", "", c.ip)
					h.store.TouchLastSeen(c.userID)
				}(client)
			}
			if !client.isPeer {
				h.fanout(Message{
					Type:      MsgTypeSystem,
					Content:   fmt.Sprintf("%s left the chat", client.username),
					Timestamp: time.Now(),
				})
			}

		case f := <-h.ops:
			f()

		case msg := <-h.broadcast:
			if msg.recipients != nil {
				h.deliver(msg)
				continue
			}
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

// deliver sends a private (DM / group) message only to its recipients.
// Federation peers never receive these.
func (h *Hub) deliver(msg Message) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	for c := range h.clients {
		if c.isPeer || !msg.recipients[strings.ToLower(c.username)] {
			continue
		}
		select {
		case c.send <- data:
		default:
			close(c.send)
			delete(h.clients, c)
		}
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

// The socket is authenticated by a cookie, so accepting any origin would let
// other sites hijack a user's session. checkOrigin allows only:
//   - no Origin header (the bridge, non-browser clients)
//   - Origin host == Host header (direct access)
//   - Origin host == X-Forwarded-Host, when server.trust_proxy is on
//     (nginx/Caddy that rewrite Host to the upstream address)
//   - anything listed in server.allowed_origins
var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     checkOrigin,
}

func checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		logger.Warn("ws origin rejected: unparsable Origin", "origin", origin)
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if cfg.Server.TrustProxy {
		if fh := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); fh != "" && strings.EqualFold(u.Host, fh) {
			return true
		}
	}
	for a := range strings.SplitSeq(cfg.Server.AllowedOrigins, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if strings.EqualFold(a, origin) || strings.EqualFold(a, u.Host) {
			return true
		}
	}
	logger.Warn("ws origin rejected (behind a proxy? pass Host through, or set GOCHAT_TRUST_PROXY / GOCHAT_ALLOWED_ORIGINS)",
		"origin", origin, "host", r.Host, "x_forwarded_host", r.Header.Get("X-Forwarded-Host"))
	return false
}

type Client struct {
	hub      *Hub
	conn     *websocket.Conn
	send     chan []byte
	username string
	userID   int64
	isAdmin  bool
	ip       string
	isLocal  bool // browser opened the page via localhost
	isPeer   bool // trusted bridge connection; may set username + preserve MsgID
	connID   string // identifies this connection, so a user's other tabs/devices can tell calls apart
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
				logger.Warn("ws read", "user", c.username, "err", err)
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
		msg.DBID = 0
		msg.recipients = nil
		if c.isPeer {
			// Federation only carries the public lobby.
			msg.To, msg.GroupID = "", 0
		}

		switch msg.Type {
		case MsgTypeText:
			if strings.TrimSpace(msg.Content) == "" {
				continue
			}
			if c.route(&msg) {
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
			if c.route(&msg) {
				c.hub.broadcast <- msg
			}

		case MsgTypeCall:
			c.relayCall(msg)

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
			fm := Message{
				Type:      MsgTypeFile,
				Username:  c.username,
				FileName:  filepath.Base(path),
				FileSize:  info.Size(),
				FileToken: token,
				MsgID:     generateToken(),
				To:        msg.To,
				GroupID:   msg.GroupID,
				Timestamp: time.Now(),
			}
			if c.route(&fm) {
				c.hub.broadcast <- fm
			}
		}
	}
}

// callActions are the signalling steps a browser may send.
var callActions = map[string]bool{
	"invite": true, "accept": true, "reject": true, "busy": true,
	"offer": true, "answer": true, "ice": true, "end": true, "state": true,
}

// relayCall forwards WebRTC signalling to the other user of a DM, and to the
// sender's own other connections (so a second device stops ringing when the
// call is answered on the first). Media itself goes peer-to-peer; the server
// only sees setup messages, which are never stored or federated.
func (c *Client) relayCall(msg Message) {
	if c.isPeer || c.userID == 0 || !callActions[msg.Call] || msg.CallID == "" || len(msg.CallID) > 64 {
		return
	}
	if msg.To == "" || strings.EqualFold(msg.To, c.username) {
		return
	}
	to, err := c.hub.store.UserByName(msg.To)
	if err != nil || to.Status != StatusApproved {
		c.sendSysMsg("User " + msg.To + " not found.")
		return
	}
	if msg.Call == "invite" && !c.hub.onlineUsers()[strings.ToLower(to.Username)] {
		reply, _ := json.Marshal(Message{Type: MsgTypeCall, Call: "unavailable", CallID: msg.CallID,
			Username: to.Username, To: c.username, Timestamp: time.Now()})
		select {
		case c.send <- reply:
		default:
		}
		return
	}
	msg.To = to.Username
	msg.Content, msg.FileName, msg.FileToken, msg.FileSize, msg.GroupID = "", "", "", 0, 0
	msg.ConnID = c.connID
	msg.recipients = map[string]bool{strings.ToLower(c.username): true, strings.ToLower(to.Username): true}
	if msg.Call == "invite" || msg.Call == "end" {
		logger.Info("call", "action", msg.Call, "from", c.username, "to", to.Username, "callId", msg.CallID)
	}
	c.hub.broadcast <- msg
}

// route validates and persists DM / group messages and sets their recipients.
// Lobby messages pass through untouched. Returns false if the message must be
// dropped (the client has already been told why).
func (c *Client) route(msg *Message) bool {
	store := c.hub.store
	switch {
	case msg.To != "" && msg.GroupID != 0:
		c.sendSysMsg("A message cannot be both a DM and a group message.")
		return false

	case msg.To != "":
		to, err := store.UserByName(msg.To)
		if err != nil || to.Status != StatusApproved {
			c.sendSysMsg("User " + msg.To + " not found.")
			return false
		}
		msg.To = to.Username
		if err := store.SaveDM(c.userID, to.ID, *msg); err != nil {
			logger.Error("save dm", "from", c.username, "to", msg.To, "err", err)
			c.sendSysMsg("Could not save message — not sent.")
			return false
		}
		msg.recipients = map[string]bool{strings.ToLower(c.username): true, strings.ToLower(to.Username): true}

	case msg.GroupID != 0:
		if !store.IsMember(msg.GroupID, c.userID) {
			c.sendSysMsg("You are not a member of that group.")
			return false
		}
		if err := store.SaveGroupMessage(msg.GroupID, c.userID, *msg); err != nil {
			logger.Error("save group message", "user", c.username, "group", msg.GroupID, "err", err)
			c.sendSysMsg("Could not save message — not sent.")
			return false
		}
		members, err := store.GroupMemberNames(msg.GroupID)
		if err != nil {
			return false
		}
		msg.recipients = members
	}
	return true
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
		isPeer := isPeerRequest(r)

		// Browsers must be logged in; the username comes from the session,
		// never from the query string. Bridges authenticate with the secret.
		var user *User
		username := strings.TrimSpace(r.URL.Query().Get("username"))
		if !isPeer {
			c, err := r.Cookie(sessionCookie)
			if err == nil {
				user, err = hub.store.SessionUser(c.Value)
			}
			if err != nil {
				http.Error(w, "login required", http.StatusUnauthorized)
				return
			}
			username = user.Username
		} else if username == "" {
			username = "[bridge]"
		}
		local := isLocalOrigin(r)

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			logger.Warn("ws upgrade", "err", err)
			return
		}
		client := &Client{
			hub:      hub,
			conn:     conn,
			send:     make(chan []byte, 512),
			username: username,
			ip:       clientIP(r),
			isLocal:  local,
			isPeer:   isPeer,
			connID:   generateToken()[:12],
		}
		if user != nil {
			client.userID = user.ID
			client.isAdmin = user.IsAdmin
			hub.store.LogEvent(user.ID, user.Username, "connect", "", client.ip)
			hub.store.TouchLastSeen(user.ID)
		}

		// Browser clients need session_info to configure their UI.
		// Bridge connections skip it.
		if !isPeer {
			if info, err := json.Marshal(map[string]any{
				"type":     "session_info",
				"isLocal":  local,
				"username": username,
				"isAdmin":  client.isAdmin,
				"connId":   client.connID,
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
	logger.Error("upload", "err", err)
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
	res, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	// Masking logger: configured secrets never reach the logs, and the many
	// existing log.Printf calls in dependencies go through it as well.
	lg := logger.New(logger.Options{
		Level:   cfg.Log.Level,
		Format:  cfg.Log.Format,
		Secrets: []string{cfg.Federation.PeerSecret, cfg.Admin.Password},
		// session cookie / bridge secret query parameter
		SensitiveKeys: []string{sessionCookie, "peer_secret"},
	})
	logger.SetDefault(lg)
	lg.RedirectStdLog()
	logger.Info("config loaded", "file", res.File, "sources", res.Sources)

	if cfg.Server.MaxUploadMB <= 0 {
		fatal("server.max_upload_mb must be positive", "value", cfg.Server.MaxUploadMB)
	}
	maxUploadBytes = cfg.Server.MaxUploadMB << 20
	logger.Info("max upload size", "mb", cfg.Server.MaxUploadMB)

	uploadTmpDir = filepath.Join(os.TempDir(), "gochat-uploads")
	if err = os.MkdirAll(uploadTmpDir, 0o755); err != nil {
		fatal("cannot create upload dir", "dir", uploadTmpDir, "err", err)
	}
	logger.Info("uploads directory", "dir", uploadTmpDir)

	store, err := openStore(cfg.Database.Path)
	if err != nil {
		fatal("open database", "path", cfg.Database.Path, "err", err)
	}
	logger.Info("database ready", "path", cfg.Database.Path)
	ensureAdmin(store)
	go func() {
		for range time.Tick(time.Hour) {
			store.PurgeExpiredSessions()
		}
	}()

	hub := newHub(store)
	go hub.run()
	api := &API{store: store, hub: hub}

	mux := http.NewServeMux()
	api.routes(mux)
	mux.HandleFunc("/ws", wsHandler(hub))
	// File endpoints need a logged-in user; the bridge passes the peer secret.
	mux.HandleFunc("/upload", api.requireUser(uploadHandler(hub), true)) // single-request upload (used by the bridge)
	chunks := newChunkStore()
	mux.HandleFunc("/upload/init", api.requireUser(chunks.initHandler, false))
	mux.HandleFunc("/upload/chunk", api.requireUser(chunks.chunkHandler, false))
	mux.HandleFunc("/upload/status", api.requireUser(chunks.statusHandler, false))
	mux.HandleFunc("/upload/complete", api.requireUser(chunks.completeHandler(hub), false))
	mux.HandleFunc("/download", api.requireUser(downloadHandler(hub), true))
	mux.Handle("/", http.FileServer(http.Dir(cfg.Server.StaticDir)))

	logger.Info("GoChat running", "addr", cfg.Server.Addr, "federation", cfg.Federation.PeerSecret != "")
	if err := http.ListenAndServe(cfg.Server.Addr, accessLog(mux)); err != nil {
		fatal("server stopped", "err", err)
	}
}

// accessLog logs every request at debug level (GOCHAT_LOG_LEVEL=debug), which
// helps confirm whether a device can reach the server at all.
func accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.Debug("request", "ip", clientIP(r), "method", r.Method, "path", r.URL.Path, "ua", r.UserAgent())
		next.ServeHTTP(w, r)
	})
}

func fatal(msg string, args ...any) {
	logger.Error(msg, args...)
	os.Exit(1)
}
