package main

// Calls (WebRTC): ICE server configuration for the browser.
//
//	GET /api/rtc/config → {"iceServers":[...], "iceTransportPolicy":"all"|"relay"}
//
// With rtc.turn_secret set, TURN credentials follow coturn's "TURN REST API"
// scheme (coturn: use-auth-secret + static-auth-secret):
//
//	username   = "<unix expiry>:<gochat username>"
//	credential = base64(HMAC-SHA1(secret, username))
//
// so each logged-in user gets their own credentials that stop working after
// rtc.turn_ttl_hours, and the shared secret never reaches a browser.

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type iceServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// turnCredentials returns coturn REST-API credentials for user, valid for ttl.
func turnCredentials(secret, user string, ttl time.Duration, now time.Time) (username, credential string) {
	username = strconv.FormatInt(now.Add(ttl).Unix(), 10) + ":" + user
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(username))
	return username, base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (a *API) rtcConfig(w http.ResponseWriter, r *http.Request) {
	servers := []iceServer{}
	if stun := splitList(cfg.RTC.StunURLs); len(stun) > 0 {
		servers = append(servers, iceServer{URLs: stun})
	}
	if turn := splitList(cfg.RTC.TurnURLs); len(turn) > 0 {
		s := iceServer{URLs: turn, Username: cfg.RTC.TurnUsername, Credential: cfg.RTC.TurnPassword}
		if cfg.RTC.TurnSecret != "" {
			ttl := time.Duration(max(cfg.RTC.TurnTTL, 1)) * time.Hour
			s.Username, s.Credential = turnCredentials(cfg.RTC.TurnSecret, currentUser(r).Username, ttl, time.Now())
		}
		servers = append(servers, s)
	}
	policy := "all"
	if cfg.RTC.RelayOnly {
		policy = "relay"
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"iceServers": servers, "iceTransportPolicy": policy})
}
