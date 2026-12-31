package panel

import (
	"crypto/sha256"
	"strings"
	"testing"
)

// No action may be left out, so this goes through all there are.
func TestEveryConfirmationTakesACode(t *testing.T) {
	c := newPanel(t, nil).setup()
	for kind := range destroyers {
		h := sha256.Sum256([]byte(kind))
		if _, err := c.p.db.Exec("INSERT INTO confirms(hash,session,kind,target,preview,expires_at) SELECT ?,hash,?,'nothing','{\"type\":\"it\"}',? FROM sessions", h[:], kind, now()+60); err != nil {
			t.Fatal(err)
		}
		for _, code := range []string{"", "12345"} {
			if b := c.want(403, "POST", "/api/confirm/run", map[string]string{"token": kind, "typed": "it", "code": code}); !strings.Contains(b, "2FA code") {
				t.Errorf("%s: %s", kind, b)
			}
			c.p.tries.ok("2fa:1") // or it makes us wait
		}
	}
	var left int
	if err := c.p.db.QueryRow("SELECT count(*) FROM confirms").Scan(&left); err != nil || left != len(destroyers) {
		t.Fatalf("%d of %d left: %v", left, len(destroyers), err)
	}
}
