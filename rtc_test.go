package main

import (
	"testing"
	"time"
)

// Matches coturn's TURN REST API check: base64(HMAC-SHA1(secret, "expiry:user")).
func TestTurnCredentials(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	u, c := turnCredentials("s3cret", "alice", time.Hour, now)
	if u != "1700003600:alice" {
		t.Fatalf("username = %q", u)
	}
	// echo -n "1700003600:alice" | openssl dgst -sha1 -hmac s3cret -binary | base64
	if c != "YAFdW/YDZewZsR1QSgUk2IrfbRI=" {
		t.Fatalf("credential = %q", c)
	}
}
