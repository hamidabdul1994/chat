package main

// DM body compression.
//
// Why compress inside SQLite rather than writing DMs to compressed files:
//   - one atomic, crash-safe store (WAL) instead of many files + manual locking
//   - indexed paging per conversation ("last 50", "older than id X") for free
//   - deleting a user / conversation is one DELETE, not file rewriting
//   - a gzip file can only be appended to as a stream; reading "the last 50
//     messages" means decompressing the whole thing
//
// Each body is stored as   [1 codec byte][payload]:
//   0x00  raw UTF-8  (used when compression would not save space — typical for
//         very short messages such as "ok 👍")
//   0x01  raw DEFLATE (RFC 1951, Go stdlib — no extra dependency)
//
// The codec byte lets us switch algorithms later (e.g. zstd with a trained
// dictionary) without migrating old rows.

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	codecRaw     byte = 0x00
	codecDeflate byte = 0x01

	// Below this length deflate's header overhead nearly always loses.
	compressMinLen = 64
	// Guard against decompression bombs from a corrupted/malicious row.
	maxDecompressed = 4 << 20
)

var flateWriters = sync.Pool{New: func() any {
	w, _ := flate.NewWriter(nil, flate.BestCompression)
	return w
}}

func compressText(s string) []byte {
	raw := append([]byte{codecRaw}, s...)
	if len(s) < compressMinLen {
		return raw
	}
	var buf bytes.Buffer
	buf.WriteByte(codecDeflate)
	w := flateWriters.Get().(*flate.Writer)
	w.Reset(&buf)
	_, err := w.Write([]byte(s))
	if err == nil {
		err = w.Close()
	}
	flateWriters.Put(w)
	if err != nil || buf.Len() >= len(raw) {
		return raw
	}
	return buf.Bytes()
}

func decompressText(b []byte) (string, error) {
	if len(b) == 0 {
		return "", errors.New("empty body")
	}
	switch b[0] {
	case codecRaw:
		return string(b[1:]), nil
	case codecDeflate:
		r := flate.NewReader(bytes.NewReader(b[1:]))
		defer r.Close()
		out, err := io.ReadAll(io.LimitReader(r, maxDecompressed+1))
		if err != nil {
			return "", err
		}
		if len(out) > maxDecompressed {
			return "", errors.New("decompressed body too large")
		}
		return string(out), nil
	default:
		return "", fmt.Errorf("unknown codec 0x%02x", b[0])
	}
}
