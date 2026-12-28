package panel

import (
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// An owner who lost the password or the phone gets back in with a link that
// only root on the panel's server can make. The command leaves a file for the
// panel to find. Until the link is used, the old login goes on working.

const (
	resetFile = "login-reset"
	resetLife = 30 * time.Minute
)

type loginReset struct {
	Hash    []byte `json:"hash"`
	TOTP    []byte `json:"totp"`
	Expires int64  `json:"expires"`
}

// NewLoginReset is for the iwos-panel command, next to a panel that runs. It
// gives the code for the link; a former one stops working.
func NewLoginReset(dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, "setup-code")); err == nil {
		return "", errors.New("the panel has no owner yet, so there is nothing to reset. Run sudo iwos-panel status to see the setup code")
	}
	in, err := os.Stat(filepath.Join(dir, "panel.db"))
	if err != nil {
		return "", errors.New("the panel has no data yet")
	}
	tok := base64.RawURLEncoding.EncodeToString(random(24))
	b, err := json.Marshal(loginReset{hashOf(tok), random(20), time.Now().Add(resetLife).Unix()})
	if err != nil {
		return "", err
	}
	// The folder belongs to the panel's user, so root doesn't follow links there.
	f, err := os.CreateTemp(dir, "."+resetFile+"-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if s, ok := in.Sys().(*syscall.Stat_t); ok && err == nil {
		err = f.Chown(int(s.Uid), int(s.Gid))
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	return tok, os.Rename(f.Name(), filepath.Join(dir, resetFile))
}

func (p *Panel) resetting(r *http.Request, tok string) (*loginReset, *User, error) {
	key := "reset:" + clientIP(r)
	if err := p.throttled(key); err != nil {
		return nil, nil, err
	}
	var v loginReset
	b, err := os.ReadFile(filepath.Join(p.cfg.DataDir, resetFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if err != nil || json.Unmarshal(b, &v) != nil || len(v.TOTP) == 0 || v.Expires <= now() || subtle.ConstantTimeCompare(v.Hash, hashOf(strings.TrimSpace(tok))) != 1 {
		p.tries.fail(key)
		return nil, nil, userErr(http.StatusForbidden, "This link was used, replaced or is older than 30 minutes. Run sudo iwos-panel reset-login on the panel's server for a new one.")
	}
	var u User
	err = p.db.QueryRowContext(r.Context(), "SELECT id,email,name,role FROM users WHERE role='owner' ORDER BY id LIMIT 1").Scan(&u.ID, &u.Email, &u.Name, &u.Role)
	return &v, &u, err
}

func (p *Panel) handleResetBegin(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Token string }](r)
	if err != nil {
		return err
	}
	v, u, err := p.resetting(r, in.Token)
	if err != nil {
		return err
	}
	sec := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(v.TOTP)
	return reply(w, map[string]string{"email": u.Email, "secret": sec, "uri": totpURI(u.Email, sec)})
}

func (p *Panel) handleReset(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Token, Password, Code string }](r)
	if err != nil {
		return err
	}
	p.resetMu.Lock() // a link works once
	defer p.resetMu.Unlock()
	v, u, err := p.resetting(r, in.Token)
	if err != nil {
		return err
	}
	if len(in.Password) < 12 || len(in.Password) > 200 {
		return userErr(400, "Use a password of at least 12 characters.")
	}
	step := totpStep(v.TOTP, strings.ReplaceAll(in.Code, " ", ""), time.Now())
	if step == 0 {
		return userErr(400, "That 2FA code isn't right. Check the clock on your phone.")
	}
	hash := hashPassword(in.Password)
	if err := p.inTx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE users SET password=?,totp=?,totp_step=? WHERE id=?", hash, p.vault.seal(string(v.TOTP), "totp"), step, u.ID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM sessions WHERE user_id=?", u.ID); err != nil {
			return err
		}
		return os.Remove(filepath.Join(p.cfg.DataDir, resetFile))
	}); err != nil {
		return err
	}
	p.tries.ok("user:"+u.Email, "ip:"+clientIP(r))
	p.audit(r.Context(), u.Name, clientIP(r), "login.reset", u.Email, "new password and 2FA, with a link from the panel's server")
	return p.startSession(w, r, u.ID)
}
