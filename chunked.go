package main

// Chunked (resumable) uploads.
//
//	POST /upload/init                       {"fileName","fileSize"} → {"uploadId","chunkSize","totalChunks"}
//	PUT  /upload/chunk?uploadId=&index=N    raw bytes of chunk N     → {"received","totalChunks"}
//	GET  /upload/status?uploadId=           → {"received":[...], "totalChunks"}
//	POST /upload/complete?uploadId=         → {"token","fileName","fileSize"}
//
// Chunks may arrive in any order and may be re-sent (each is written at its own
// offset), so the client can upload in parallel and retry failed chunks safely.
// The file only becomes downloadable after /complete confirms every chunk.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	logger "github.com/hamidabdul1994/go-logger"
)

const (
	chunkSize        = 8 << 20 // 8 MB
	uploadSessionTTL = 1 * time.Hour
)

type uploadSession struct {
	mu          sync.Mutex
	id          string
	fileName    string
	fileSize    int64
	totalChunks int
	partPath    string
	file        *os.File
	received    []bool
	count       int
	lastActive  time.Time
	done        bool
}

type chunkStore struct {
	mu       sync.Mutex
	sessions map[string]*uploadSession
}

func newChunkStore() *chunkStore {
	s := &chunkStore{sessions: make(map[string]*uploadSession)}
	go s.reapLoop()
	return s
}

func (s *chunkStore) get(id string) *uploadSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

func (s *chunkStore) remove(id string) {
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

// reapLoop deletes uploads that were abandoned part-way.
func (s *chunkStore) reapLoop() {
	for range time.Tick(5 * time.Minute) {
		s.mu.Lock()
		for id, u := range s.sessions {
			u.mu.Lock()
			if time.Since(u.lastActive) > uploadSessionTTL {
				u.file.Close()
				os.Remove(u.partPath)
				delete(s.sessions, id)
				logger.Info("upload expired after inactivity", "upload", id, "file", u.fileName)
			}
			u.mu.Unlock()
		}
		s.mu.Unlock()
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *chunkStore) initHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		FileName string `json:"fileName"`
		FileSize int64  `json:"fileSize"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.FileName == "" || req.FileSize <= 0 {
		http.Error(w, "fileName and fileSize are required", http.StatusBadRequest)
		return
	}
	if req.FileSize > maxUploadBytes {
		http.Error(w, fmt.Sprintf("file too large (max %d MB)", maxUploadBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}

	id := generateToken()
	safeName := filepath.Base(filepath.Clean(req.FileName))
	partPath := filepath.Join(uploadTmpDir, id+"_"+safeName+".part")
	f, err := os.Create(partPath)
	if err != nil {
		http.Error(w, "cannot create destination file", http.StatusInternalServerError)
		return
	}

	total := int((req.FileSize + chunkSize - 1) / chunkSize)
	u := &uploadSession{
		id:          id,
		fileName:    safeName,
		fileSize:    req.FileSize,
		totalChunks: total,
		partPath:    partPath,
		file:        f,
		received:    make([]bool, total),
		lastActive:  time.Now(),
	}
	s.mu.Lock()
	s.sessions[id] = u
	s.mu.Unlock()

	writeJSON(w, map[string]any{"uploadId": id, "chunkSize": chunkSize, "totalChunks": total})
}

func (s *chunkStore) chunkHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	u := s.get(r.URL.Query().Get("uploadId"))
	if u == nil {
		http.Error(w, "unknown or expired uploadId", http.StatusNotFound)
		return
	}
	index, err := strconv.Atoi(r.URL.Query().Get("index"))
	if err != nil || index < 0 || index >= u.totalChunks {
		http.Error(w, "invalid chunk index", http.StatusBadRequest)
		return
	}

	offset := int64(index) * chunkSize
	want := int64(chunkSize)
	if rem := u.fileSize - offset; rem < want {
		want = rem
	}

	// Read the whole chunk before writing so a dropped connection never
	// leaves a half-written chunk marked as received.
	buf, err := io.ReadAll(http.MaxBytesReader(w, r.Body, want+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "chunk larger than expected", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "chunk read failed", http.StatusBadRequest)
		}
		return
	}
	if int64(len(buf)) != want {
		http.Error(w, fmt.Sprintf("chunk %d: expected %d bytes, got %d", index, want, len(buf)), http.StatusBadRequest)
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done {
		http.Error(w, "upload already completed", http.StatusConflict)
		return
	}
	if _, err := u.file.WriteAt(buf, offset); err != nil {
		logger.Error("upload chunk write", "upload", u.id, "chunk", index, "err", err)
		http.Error(w, "write failed", http.StatusInternalServerError)
		return
	}
	if !u.received[index] {
		u.received[index] = true
		u.count++
	}
	u.lastActive = time.Now()

	writeJSON(w, map[string]any{"received": u.count, "totalChunks": u.totalChunks})
}

func (s *chunkStore) statusHandler(w http.ResponseWriter, r *http.Request) {
	u := s.get(r.URL.Query().Get("uploadId"))
	if u == nil {
		http.Error(w, "unknown or expired uploadId", http.StatusNotFound)
		return
	}
	u.mu.Lock()
	got := make([]int, 0, u.count)
	for i, ok := range u.received {
		if ok {
			got = append(got, i)
		}
	}
	total := u.totalChunks
	u.mu.Unlock()
	writeJSON(w, map[string]any{"received": got, "totalChunks": total})
}

func (s *chunkStore) completeHandler(hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		u := s.get(r.URL.Query().Get("uploadId"))
		if u == nil {
			http.Error(w, "unknown or expired uploadId", http.StatusNotFound)
			return
		}

		u.mu.Lock()
		defer u.mu.Unlock()
		if u.count != u.totalChunks {
			missing := make([]int, 0)
			for i, ok := range u.received {
				if !ok {
					missing = append(missing, i)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"error": "upload incomplete", "missing": missing})
			return
		}

		if err := u.file.Close(); err != nil {
			http.Error(w, "finalize failed", http.StatusInternalServerError)
			return
		}
		token := generateToken()
		finalPath := filepath.Join(uploadTmpDir, token+"_"+u.fileName)
		if err := os.Rename(u.partPath, finalPath); err != nil {
			http.Error(w, "finalize failed", http.StatusInternalServerError)
			return
		}
		u.done = true
		s.remove(u.id)

		hub.filesMu.Lock()
		hub.files[token] = finalPath
		hub.filesMu.Unlock()

		logger.Info("upload complete", "upload", u.id, "file", u.fileName, "bytes", u.fileSize, "chunks", u.totalChunks)
		writeJSON(w, map[string]any{"token": token, "fileName": u.fileName, "fileSize": u.fileSize})
	}
}
