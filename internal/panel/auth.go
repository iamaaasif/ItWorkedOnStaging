package panel

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	cookieName  = "__Host-iwos"
	sessionLife = 12 * time.Hour
	sessionIdle = 2 * time.Hour
	elevateFor  = 5 * time.Minute
)

type User struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	// Limited people only reach some servers and products; see limits.go.
	Limited bool `json:"limited"`
}

type session struct {
	User
	hash     []byte
	elevated int64
}

// canDestroy: only owners and admins may run destructive actions.
func (s *session) canDestroy() bool { return s.Role == "owner" || s.Role == "admin" }

// --- passwords

var argonSlots = make(chan struct{}, 2) // each hash takes 64 MB; don't let logins eat the server

func argon(pw string, salt []byte) []byte {
	argonSlots <- struct{}{}
	defer func() { <-argonSlots }()
	return argon2.IDKey([]byte(pw), salt, 3, 64<<10, 2, 32)
}

func hashPassword(pw string) string {
	salt := random(16)
	return "a1$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(argon(pw, salt))
}

func checkPassword(stored, pw string) bool {
	f := strings.Split(stored, "$")
	if len(f) != 3 || f[0] != "a1" {
		return false
	}
	salt, err1 := hex.DecodeString(f[1])
	want, err2 := hex.DecodeString(f[2])
	return err1 == nil && err2 == nil && subtle.ConstantTimeCompare(want, argon(pw, salt)) == 1
}

// --- 2FA codes (RFC 6238: SHA-1, 30 seconds, 6 digits)

func totp(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	s := m.Sum(nil)
	o := s[len(s)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(s[o:])&0x7fffffff)%1_000_000)
}

// totpStep returns the time step a code belongs to, or 0. One step either side
// is accepted for clock drift.
func totpStep(secret []byte, code string, at time.Time) int64 {
	cur := at.Unix() / 30
	found := int64(0)
	for s := cur - 1; s <= cur+1; s++ {
		if subtle.ConstantTimeCompare([]byte(totp(secret, s)), []byte(code)) == 1 {
			found = s
		}
	}
	return found
}

// useCode accepts each code once.
func (p *Panel) useCode(ctx context.Context, userID int64, code string) error {
	var box []byte
	if err := p.db.QueryRowContext(ctx, "SELECT totp FROM users WHERE id=?", userID).Scan(&box); err != nil {
		return err
	}
	sec, err := p.vault.open(box, "totp")
	if err != nil {
		return err
	}
	step := totpStep([]byte(sec), strings.ReplaceAll(code, " ", ""), time.Now())
	if step == 0 {
		return userErr(http.StatusForbidden, "That 2FA code isn't right.")
	}
	res, err := p.db.ExecContext(ctx, "UPDATE users SET totp_step=? WHERE id=? AND totp_step<?", step, userID, step)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return userErr(http.StatusForbidden, "That 2FA code was already used. Wait for the next one.")
	}
	return nil
}

// --- guessing limits

// throttle allows a few failures per key, then makes the caller wait.
type throttle struct {
	mu sync.Mutex
	m  map[string]*strikes
}
type strikes struct {
	n     int
	until time.Time
}

func (t *throttle) wait(keys ...string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.waiting(keys)
}

// take counts a try as wrong before it is looked at, and ok takes that back.
// Otherwise many tries at the same moment would all get in before the first
// one counts.
func (t *throttle) take(keys ...string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := t.waiting(keys)
	if d <= 0 {
		t.count(keys)
	}
	return d
}

func (t *throttle) waiting(keys []string) time.Duration {
	var d time.Duration
	for _, k := range keys {
		if s := t.m[k]; s != nil {
			d = max(d, time.Until(s.until))
		}
	}
	return d
}

func (t *throttle) fail(keys ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.count(keys)
}

func (t *throttle) count(keys []string) {
	if len(t.m) > 10000 {
		for k, s := range t.m {
			if time.Since(s.until) > time.Hour {
				delete(t.m, k)
			}
		}
	}
	for _, k := range keys {
		s := t.m[k]
		if s == nil || time.Since(s.until) > time.Hour {
			s = &strikes{until: time.Now()}
			t.m[k] = s
		}
		s.n++
		if s.n >= 5 {
			s.until = time.Now().Add(min(15*time.Minute, time.Duration(1<<min(s.n-5, 10))*10*time.Second))
		} else {
			s.until = time.Now()
		}
	}
}

func (t *throttle) ok(keys ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range keys {
		delete(t.m, k)
	}
}

func (p *Panel) throttled(keys ...string) error { return tooMany(p.tries.wait(keys...)) }

func tooMany(d time.Duration) error {
	if d > 0 {
		return userErr(http.StatusTooManyRequests, fmt.Sprintf("Too many wrong tries. Try again in %d seconds.", int(d.Seconds())+1))
	}
	return nil
}

// --- first run

func (p *Panel) needsSetup(ctx context.Context) (bool, error) {
	var n int
	err := p.db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&n)
	return n == 0, err
}

func (p *Panel) checkSetup(r *http.Request, token string) error {
	need, err := p.needsSetup(r.Context())
	if err != nil {
		return err
	}
	if !need {
		return userErr(http.StatusConflict, "The panel is already set up.")
	}
	if err := p.throttled("setup"); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(p.setupToken)) != 1 {
		p.tries.fail("setup")
		return userErr(http.StatusForbidden, "That setup code isn't right. Run sudo iwos-panel status on the panel's server to see it.")
	}
	return nil
}

func (p *Panel) handleSetupBegin(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Token, Email string }](r)
	if err != nil {
		return err
	}
	if err := p.checkSetup(r, in.Token); err != nil {
		return err
	}
	sec := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(p.setupTOTP)
	return reply(w, map[string]string{"secret": sec, "uri": totpURI(in.Email, sec)})
}

func (p *Panel) handleSetup(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Token, Email, Name, Password, Code string }](r)
	if err != nil {
		return err
	}
	if err := p.checkSetup(r, in.Token); err != nil {
		return err
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	if a, err := mail.ParseAddress(in.Email); err != nil || a.Address != in.Email {
		return userErr(400, "Enter a valid email address.")
	}
	if strings.TrimSpace(in.Name) == "" {
		return userErr(400, "Enter your name.")
	}
	if len(in.Password) < 12 || len(in.Password) > 200 {
		return userErr(400, "Use a password of at least 12 characters.")
	}
	step := totpStep(p.setupTOTP, in.Code, time.Now())
	if step == 0 {
		return userErr(400, "That 2FA code isn't right. Check the clock on your phone.")
	}
	res, err := p.db.ExecContext(r.Context(), `INSERT INTO users(email,name,role,password,totp,totp_step,created_at)
		SELECT ?,?,'owner',?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM users)`,
		in.Email, strings.TrimSpace(in.Name), hashPassword(in.Password), p.vault.seal(string(p.setupTOTP), "totp"), step, now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return userErr(http.StatusConflict, "The panel is already set up.")
	}
	_ = os.Remove(filepath.Join(p.cfg.DataDir, "setup-code"))
	id, _ := res.LastInsertId()
	p.audit(r.Context(), in.Name, clientIP(r), "panel.setup", in.Email, "")
	return p.startSession(w, r, id)
}

// --- sessions

func (p *Panel) handleLogin(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Email, Password, Code string }](r)
	if err != nil {
		return err
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	keys := []string{"ip:" + clientIP(r), "user:" + in.Email}
	if err := tooMany(p.tries.take(keys...)); err != nil {
		return err
	}
	var id int64
	var stored, name string
	err = p.db.QueryRowContext(r.Context(), "SELECT id,password,name FROM users WHERE email=?", in.Email).Scan(&id, &stored, &name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if stored == "" {
		stored = p.dummyHash // same work either way, so timing doesn't reveal who has an account
	}
	good := checkPassword(stored, in.Password) && id != 0
	if good {
		good = p.useCode(r.Context(), id, in.Code) == nil
	}
	if !good {
		p.audit(r.Context(), "unknown", clientIP(r), "login.failed", in.Email, "")
		return userErr(http.StatusForbidden, "Email, password or 2FA code isn't right. Each code works once.")
	}
	p.tries.ok(keys...)
	p.audit(r.Context(), name, clientIP(r), "login", in.Email, "")
	return p.startSession(w, r, id)
}

func (p *Panel) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	tok := base64.RawURLEncoding.EncodeToString(random(32))
	h := sha256.Sum256([]byte(tok))
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO sessions(hash,user_id,created_at,seen_at) VALUES(?,?,?,?)", h[:], userID, now(), now()); err != nil {
		return err
	}
	p.setCookie(w, tok, int(sessionLife.Seconds()))
	return reply(w, map[string]bool{"ok": true})
}

func (p *Panel) setCookie(w http.ResponseWriter, v string, age int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: v, Path: "/", MaxAge: age, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
}

// session returns who is asking, or nil.
func (p *Panel) session(r *http.Request) (*session, error) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil, nil
	}
	h := sha256.Sum256([]byte(c.Value))
	s := &session{hash: h[:]}
	var created, seen int64
	err = p.db.QueryRowContext(r.Context(), `SELECT u.id,u.email,u.name,u.role,u.limited,s.created_at,s.seen_at,s.elevated_until
		FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.hash=?`, h[:]).Scan(&s.ID, &s.Email, &s.Name, &s.Role, &s.Limited, &created, &seen, &s.elevated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t := now()
	if t-created > int64(sessionLife.Seconds()) || t-seen > int64(sessionIdle.Seconds()) {
		_, err := p.db.ExecContext(r.Context(), "DELETE FROM sessions WHERE hash=?", h[:])
		return nil, err
	}
	if t-seen > 60 && r.URL.Path != "/api/live" { // an open tab alone isn't activity
		_, _ = p.db.ExecContext(r.Context(), "UPDATE sessions SET seen_at=? WHERE hash=?", t, h[:])
	}
	return s, nil
}

func (p *Panel) handleLogout(w http.ResponseWriter, r *http.Request, s *session) error {
	_, err := p.db.ExecContext(r.Context(), "DELETE FROM sessions WHERE hash=?", s.hash)
	p.setCookie(w, "", -1)
	if err != nil {
		return err
	}
	return reply(w, nil)
}

// handleElevate lets a session see secrets for a few minutes after a 2FA code.
func (p *Panel) handleElevate(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Code string }](r)
	if err != nil {
		return err
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	until := time.Now().Add(elevateFor).Unix()
	if _, err := p.db.ExecContext(r.Context(), "UPDATE sessions SET elevated_until=? WHERE hash=?", until, s.hash); err != nil {
		return err
	}
	p.log(r, s, "secrets.unlock", s.Email, "for 5 minutes")
	return reply(w, map[string]int64{"until": until})
}

func (p *Panel) check2FA(r *http.Request, s *session, code string) error {
	key := fmt.Sprintf("2fa:%d", s.ID)
	if err := tooMany(p.tries.take(key)); err != nil {
		return err
	}
	if err := p.useCode(r.Context(), s.ID, code); err != nil {
		return err
	}
	p.tries.ok(key)
	return nil
}

// --- audit

func (p *Panel) audit(ctx context.Context, who, ip, action, target, detail string) {
	// An action that happened must be logged even if the browser has gone.
	res, err := p.db.ExecContext(context.WithoutCancel(ctx), "INSERT INTO audit(at,who,ip,action,target,detail) VALUES(?,?,?,?,?,?)", now(), who, ip, action, target, detail)
	if err != nil {
		p.Log.Error("audit write failed", "action", action, "target", target, "err", err)
		return
	}
	id, _ := res.LastInsertId()
	p.bus.publish("audit", AuditEntry{id, now(), who, ip, action, target, detail})
}

func (p *Panel) log(r *http.Request, s *session, action, target, detail string) {
	p.audit(r.Context(), s.Name, clientIP(r), action, target, detail)
}

type AuditEntry struct {
	ID     int64  `json:"id"`
	At     int64  `json:"at"`
	Who    string `json:"who"`
	IP     string `json:"ip"`
	Action string `json:"action"`
	Target string `json:"target"`
	Detail string `json:"detail"`
}

func (p *Panel) auditList(ctx context.Context, before int64, limit int) ([]AuditEntry, error) {
	return rows(ctx, p.db, func(r *sql.Rows, a *AuditEntry) error {
		return r.Scan(&a.ID, &a.At, &a.Who, &a.IP, &a.Action, &a.Target, &a.Detail)
	}, "SELECT id,at,who,ip,action,target,detail FROM audit WHERE (?=0 OR id<?) AND "+inAudit(ctx)+" ORDER BY id DESC LIMIT ?", before, before, limit)
}
