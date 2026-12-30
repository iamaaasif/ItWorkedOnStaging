package panel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

// --- what a role may do

const inviteLife = 3 * 24 * time.Hour

// rank orders the roles. Somebody with an unknown one may do nothing.
var rank = map[string]int{"viewer": 1, "developer": 2, "admin": 3, "owner": 4}

// routeRole says which role a route takes at least, if it isn't the usual one:
// viewer to look, admin for the rest. So a route that somebody forgets here is
// closed, unless it only reads.
var routeRole = map[string]string{
	"POST /api/logout":  "viewer",
	"POST /api/elevate": "viewer",

	// A developer brings out new versions and gets them running again.
	"POST /api/apps/{id}/deploy":                      "developer",
	"POST /api/apps/{id}/rollback":                    "developer",
	"POST /api/apps/{id}/restart":                     "developer",
	"POST /api/servers/{sid}/docker/{project}/deploy": "developer",
	"POST /api/servers/{sid}/docker/{project}/action": "developer",
	"POST /api/servers/{sid}/running/action":          "developer",
	"POST /api/servers/{sid}/running/update":          "developer",
	"GET /api/servers/{sid}/running/logs/zip":         "developer",
	"POST /api/do/apps/{doid}/{act}":                  "developer",
	"POST /api/jobs/{id}/cancel":                      "developer",
	"GET /api/apps/{id}/download":                     "developer",
	"GET /api/apps/{id}/zip":                          "developer",

	// These only read, but what they read is secret or about customers.
	"GET /api/env/reveal":                                    "admin",
	"GET /api/servers/{sid}/docker/{project}/env/reveal":     "admin",
	"GET /api/servers/{sid}/docker/{project}/file":           "admin",
	"GET /api/servers/{sid}/docker/{project}/db":             "admin",
	"GET /api/servers/{sid}/docker/{project}/db/tables":      "admin",
	"GET /api/servers/{sid}/docker/{project}/db/rows":        "admin",
	"GET /api/servers/{sid}/docker/{project}/db/slow":        "admin",
	"GET /api/databases/{id}/slow":                           "admin",
	"GET /api/servers/{sid}/files":                           "admin",
	"GET /api/servers/{sid}/files/read":                      "admin",
	"GET /api/servers/{sid}/files/size":                      "admin",
	"GET /api/servers/{sid}/files/download":                  "admin",
	"GET /api/servers/{sid}/files/zip":                       "admin",
	"GET /api/servers/{sid}/docker/{project}/files":          "admin",
	"GET /api/servers/{sid}/docker/{project}/files/read":     "admin",
	"GET /api/servers/{sid}/docker/{project}/files/size":     "admin",
	"GET /api/servers/{sid}/docker/{project}/files/download": "admin",
	"GET /api/servers/{sid}/docker/{project}/files/zip":      "admin",
	"GET /api/backups/{id}/download":                         "admin",
	"GET /api/databases/{id}/tables":                         "admin",
	"GET /api/databases/{id}/rows":                           "admin",
	"GET /api/do/apps/{doid}/console":                        "admin",

	"GET /api/team":                 "owner",
	"POST /api/team/invites":        "owner",
	"DELETE /api/team/invites/{id}": "owner",
	"PUT /api/team/{id}":            "owner",
	"POST /api/team/addresses":      "owner",
	"DELETE /api/team/addresses":    "owner",
}

func roleFor(pat string) string {
	if r := routeRole[pat]; r != "" {
		return r
	}
	if strings.HasPrefix(pat, "GET ") {
		return "viewer"
	}
	return "admin"
}

func (s *session) atLeast(role string) error {
	if rank[s.Role] >= rank[role] {
		return nil
	}
	who := map[string]string{"viewer": "People with a role", "developer": "Developers, admins and the owner", "admin": "Admins and the owner", "owner": "The owner"}[role]
	return userErr(http.StatusForbidden, fmt.Sprintf("Your role is %s. %s can do this.", s.Role, who))
}

func canInvite(role string) error {
	if role != "viewer" && role != "developer" && role != "admin" {
		return userErr(400, "Pick viewer, developer or admin.")
	}
	return nil
}

// --- addresses that may open the panel

type allowedAddress struct {
	Prefix string `json:"prefix"`
	Note   string `json:"note"`
	By     string `json:"by"`
	At     int64  `json:"at"`
}

// loadAllowed reads the added addresses into memory, where every request
// looks. It has to run after each change of the table.
func (p *Panel) loadAllowed(ctx context.Context) error {
	p.allowMu.Lock()
	defer p.allowMu.Unlock()
	l, err := rows(ctx, p.db, func(r *sql.Rows, v *string) error { return r.Scan(v) }, `SELECT prefix FROM allowed
		WHERE invite_id IS NULL OR invite_id IN (SELECT id FROM invites WHERE expires_at>?)`, now())
	if err != nil {
		return err
	}
	var nets []netip.Prefix
	for _, s := range l {
		if n, err := netip.ParsePrefix(s); err == nil {
			nets = append(nets, n)
		}
	}
	p.allowed.Store(&nets)
	return nil
}

func (p *Panel) mayOpen(ip netip.Addr) bool {
	if len(p.cfg.Allow) == 0 { // Cloudflare Access is the fence then
		return true
	}
	more := p.allowed.Load()
	return inAny(p.cfg.Allow, ip) || more != nil && inAny(*more, ip)
}

// address reads what the owner typed: one address, or a small network.
func (p *Panel) address(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	n, err := netip.ParsePrefix(s)
	if err != nil {
		ip, err := netip.ParseAddr(s)
		if err != nil || ip.Zone() != "" {
			return n, userErr(400, "Enter an address such as 203.0.113.7, or a network such as 203.0.113.0/24.")
		}
		n = netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen())
	}
	n = n.Masked()
	if n.Addr().Is4In6() || n.Addr().Is4() && n.Bits() < 16 || n.Addr().Is6() && n.Bits() < 32 {
		return n, userErr(400, "That lets too many strangers in. Use /16 or smaller, or /32 or smaller for IPv6.")
	}
	if slices.ContainsFunc(p.cfg.TrustProxy, n.Overlaps) {
		return n, userErr(400, "That is the address of the proxy in front of the panel. It would let in everyone who comes through it.")
	}
	return n, nil
}

func allowAddress(ctx context.Context, tx *sql.Tx, n netip.Prefix, note, by string, invite any) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO allowed(prefix,note,by,created_at,invite_id) VALUES(?,?,?,?,?)", n.String(), note, by, now(), invite)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return userErr(http.StatusConflict, n.String()+" is on the list already.")
	}
	return err
}

func (p *Panel) handleAddressAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Address, Note, Code string }](r)
	if err != nil {
		return err
	}
	n, err := p.address(in.Address)
	if err != nil {
		return err
	}
	if len(in.Note) > 100 {
		return userErr(400, "Keep the note under 100 characters.")
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	if err := p.inTx(r.Context(), func(tx *sql.Tx) error {
		return allowAddress(r.Context(), tx, n, strings.TrimSpace(in.Note), s.Name, nil)
	}); err != nil {
		return err
	}
	p.log(r, s, "team.address", n.String(), "may open the panel")
	return reply(w, nil)
}

func (p *Panel) handleAddressRemove(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Prefix string }](r)
	if err != nil {
		return err
	}
	n, err := netip.ParsePrefix(in.Prefix)
	if err != nil {
		return errNotFound
	}
	if me, _ := netip.ParseAddr(clientIP(r)); n.Contains(me) && !inAny(p.cfg.Allow, me) {
		return userErr(http.StatusConflict, "You use the panel from there yourself, so this would lock you out.")
	}
	if err := p.inTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM allowed WHERE prefix=?", n.String())
		return err
	}); err != nil {
		return err
	}
	p.log(r, s, "team.address", n.String(), "may no longer open the panel")
	return reply(w, nil)
}

// inTx runs a change of the team and takes the addresses up again after it.
func (p *Panel) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return p.loadAllowed(context.WithoutCancel(ctx))
}

// --- people

type member struct {
	User
	Since  int64   `json:"since"`
	Seen   int64   `json:"seen"`   // 0 if not signed in
	Limits *Limits `json:"limits"` // nil for everything
}

type invite struct {
	ID      int64   `json:"id"`
	Email   string  `json:"email"`
	Role    string  `json:"role"`
	Limits  *Limits `json:"limits"` // nil for everything
	By      string  `json:"by"`
	Expires int64   `json:"expires"`
	Address string  `json:"address"`
}

func (p *Panel) handleTeam(w http.ResponseWriter, r *http.Request, s *session) error {
	ctx := r.Context()
	limits, err := p.readLimits(ctx, "user_id")
	if err != nil {
		return err
	}
	theirs, err := p.readLimits(ctx, "invite_id")
	if err != nil {
		return err
	}
	people, err := rows(ctx, p.db, func(r *sql.Rows, v *member) error {
		err := r.Scan(&v.ID, &v.Email, &v.Name, &v.Role, &v.Limited, &v.Since, &v.Seen)
		v.Limits = limitsFor(limits, v.ID, v.Limited)
		return err
	}, "SELECT id,email,name,role,limited,created_at,coalesce((SELECT max(seen_at) FROM sessions WHERE user_id=users.id),0) FROM users ORDER BY id")
	if err != nil {
		return err
	}
	invites, err := rows(ctx, p.db, func(r *sql.Rows, v *invite) error {
		var limited bool
		err := r.Scan(&v.ID, &v.Email, &v.Role, &limited, &v.By, &v.Expires, &v.Address)
		v.Limits = limitsFor(theirs, v.ID, limited)
		return err
	}, "SELECT id,email,role,limited,by,expires_at,coalesce((SELECT prefix FROM allowed WHERE invite_id=invites.id),'') FROM invites WHERE expires_at>? ORDER BY id", now())
	if err != nil {
		return err
	}
	added, err := rows(ctx, p.db, func(r *sql.Rows, v *allowedAddress) error { return r.Scan(&v.Prefix, &v.Note, &v.By, &v.At) },
		`SELECT prefix,CASE WHEN user_id IS NULL THEN note ELSE (SELECT name FROM users WHERE id=user_id) END,by,created_at FROM allowed
		WHERE invite_id IS NULL OR invite_id IN (SELECT id FROM invites WHERE expires_at>?) ORDER BY created_at,prefix`, now())
	if err != nil {
		return err
	}
	fixed := []string{}
	for _, n := range p.cfg.Allow {
		fixed = append(fixed, n.String())
	}
	return reply(w, map[string]any{"people": people, "invites": invites, "addresses": added, "fixed": fixed, "you": clientIP(r),
		"local": !slices.ContainsFunc(p.cfg.Allow, func(n netip.Prefix) bool { return !n.Addr().IsLoopback() })})
}

func hashOf(tok string) []byte {
	h := sha256.Sum256([]byte(tok))
	return h[:]
}

func (p *Panel) handleInvite(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Email, Role, Address, Code string
		Limits                     *Limits
	}](r)
	if err != nil {
		return err
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	if a, err := mail.ParseAddress(in.Email); err != nil || a.Address != in.Email {
		return userErr(400, "Enter a valid email address.")
	}
	if err := canInvite(in.Role); err != nil {
		return err
	}
	reach, err := p.checkLimits(r.Context(), in.Limits)
	if err != nil {
		return err
	}
	var from *netip.Prefix
	if strings.TrimSpace(in.Address) != "" {
		n, err := p.address(in.Address)
		if err != nil {
			return err
		}
		from = &n
	}
	var n int
	if err := p.db.QueryRowContext(r.Context(), "SELECT count(*) FROM users WHERE email=?", in.Email).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return userErr(http.StatusConflict, in.Email+" is in the team already.")
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	tok := base64.RawURLEncoding.EncodeToString(random(24))
	if err := p.inTx(r.Context(), func(tx *sql.Tx) error {
		// A new invitation replaces the one before it, and its address.
		if _, err := tx.Exec("DELETE FROM invites WHERE email=? OR expires_at<=?", in.Email, now()); err != nil {
			return err
		}
		res, err := tx.Exec("INSERT INTO invites(hash,email,role,totp,by,created_at,expires_at) VALUES(?,?,?,?,?,?,?)",
			hashOf(tok), in.Email, in.Role, p.vault.seal(string(random(20)), "invite"), s.Name, now(), time.Now().Add(inviteLife).Unix())
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		if err := saveLimits(tx, "invites", "invite_id", id, in.Limits); err != nil || from == nil {
			return err
		}
		return allowAddress(r.Context(), tx, *from, in.Email, s.Name, id)
	}); err != nil {
		return err
	}
	detail := "as " + in.Role + ", " + reach
	if from != nil {
		detail += ", from " + from.String()
	}
	p.log(r, s, "team.invite", in.Email, detail)
	return reply(w, map[string]string{"token": tok})
}

func (p *Panel) handleInviteRemove(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var email string
	if err := p.db.QueryRowContext(r.Context(), "SELECT email FROM invites WHERE id=?", id).Scan(&email); err != nil {
		return errNotFound
	}
	if err := p.inTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM invites WHERE id=?", id)
		return err
	}); err != nil {
		return err
	}
	p.log(r, s, "team.invite", email, "invitation taken back")
	return reply(w, nil)
}

type openInvite struct {
	id          int64
	email, role string
	totp        []byte
}

func (p *Panel) invited(r *http.Request, tok string) (*openInvite, error) {
	key := "join:" + clientIP(r)
	if err := p.throttled(key); err != nil {
		return nil, err
	}
	var v openInvite
	var box []byte
	err := p.db.QueryRowContext(r.Context(), "SELECT id,email,role,totp FROM invites WHERE hash=? AND expires_at>?", hashOf(strings.TrimSpace(tok)), now()).Scan(&v.id, &v.email, &v.role, &box)
	if errors.Is(err, sql.ErrNoRows) {
		p.tries.fail(key)
		return nil, userErr(http.StatusForbidden, "This invitation was used, taken back or is older than 3 days. Ask for a new one.")
	}
	if err != nil {
		return nil, err
	}
	sec, err := p.vault.open(box, "invite")
	v.totp = []byte(sec)
	return &v, err
}

func (p *Panel) handleJoinBegin(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Token string }](r)
	if err != nil {
		return err
	}
	v, err := p.invited(r, in.Token)
	if err != nil {
		return err
	}
	sec := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(v.totp)
	return reply(w, map[string]string{"email": v.email, "role": v.role, "secret": sec, "uri": totpURI(v.email, sec)})
}

func totpURI(email, secret string) string {
	return "otpauth://totp/ItWorkedOnStaging:" + url.PathEscape(email) + "?secret=" + secret + "&issuer=ItWorkedOnStaging"
}

func (p *Panel) handleJoin(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ Token, Name, Password, Code string }](r)
	if err != nil {
		return err
	}
	v, err := p.invited(r, in.Token)
	if err != nil {
		return err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 60 {
		return userErr(400, "Enter your name.")
	}
	if len(in.Password) < 12 || len(in.Password) > 200 {
		return userErr(400, "Use a password of at least 12 characters.")
	}
	step := totpStep(v.totp, strings.ReplaceAll(in.Code, " ", ""), time.Now())
	if step == 0 {
		return userErr(400, "That 2FA code isn't right. Check the clock on your phone.")
	}
	hash := hashPassword(in.Password)
	var id int64
	if err := p.inTx(r.Context(), func(tx *sql.Tx) error {
		// The audit log names people, so two can't share a name.
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM users WHERE name=? COLLATE NOCASE", in.Name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return userErr(http.StatusConflict, "Somebody in the team has that name already. Add your last name.")
		}
		res, err := tx.Exec(`INSERT INTO users(email,name,role,limited,password,totp,totp_step,created_at) SELECT email,?,role,limited,?,?,?,? FROM invites WHERE id=?`,
			in.Name, hash, p.vault.seal(string(v.totp), "totp"), step, now(), v.id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return userErr(http.StatusConflict, "This invitation was just used or taken back.")
		}
		id, _ = res.LastInsertId()
		if _, err := tx.Exec("UPDATE limits SET user_id=?,invite_id=NULL WHERE invite_id=?", id, v.id); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE allowed SET user_id=?,invite_id=NULL WHERE invite_id=?", id, v.id); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM invites WHERE id=?", v.id)
		return err
	}); err != nil {
		return err
	}
	p.audit(r.Context(), in.Name, clientIP(r), "team.join", v.email, "as "+v.role)
	return p.startSession(w, r, id)
}

func (p *Panel) member(ctx context.Context, id int64) (*User, error) {
	var u User
	err := p.db.QueryRowContext(ctx, "SELECT id,email,name,role,limited FROM users WHERE id=?", id).Scan(&u.ID, &u.Email, &u.Name, &u.Role, &u.Limited)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return &u, err
}

func (p *Panel) handleRole(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	in, err := decode[struct {
		Role, Code string
		Limits     *Limits
		Everything bool // has to be said, so leaving the limits out can't open the rest
	}](r)
	if err != nil {
		return err
	}
	if err := canInvite(in.Role); err != nil {
		return err
	}
	if (in.Limits == nil) != in.Everything {
		return userErr(400, "Say what they can reach: everything, or which servers and products.")
	}
	reach, err := p.checkLimits(r.Context(), in.Limits)
	if err != nil {
		return err
	}
	u, err := p.member(r.Context(), id)
	if err != nil {
		return err
	}
	if u.Role == "owner" {
		return userErr(http.StatusConflict, "The owner's role can't be changed.")
	}
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	if err := p.inTx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE users SET role=? WHERE id=? AND role<>'owner'", in.Role, id); err != nil {
			return err
		}
		return saveLimits(tx, "users", "user_id", id, in.Limits)
	}); err != nil {
		return err
	}
	p.log(r, s, "team.role", u.Name, u.Role+" to "+in.Role+", "+reach)
	return reply(w, nil)
}

func previewTeamRemove(p *Panel, ctx context.Context, target string) (*Preview, error) {
	u, err := p.member(ctx, targetID(target))
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Remove " + u.Name + " from the team", Type: u.Name, Verb: "Remove", TwoFA: true}
	if u.Role == "owner" {
		pv.Block = "The owner can't be removed."
		return pv, nil
	}
	pv.Goes = []string{"The login of " + u.Name + " (" + u.Email + ", " + u.Role + "), signed out at once"}
	l, err := rows(ctx, p.db, func(r *sql.Rows, v *string) error { return r.Scan(v) }, "SELECT prefix FROM allowed WHERE user_id=? ORDER BY prefix", u.ID)
	if err != nil {
		return nil, err
	}
	if len(l) > 0 {
		pv.Goes = append(pv.Goes, "The address added for them: "+strings.Join(l, ", "))
	}
	pv.Notes = []string{"What they did stays in the audit log."}
	if u.Role == "admin" {
		pv.Notes = append(pv.Notes, "An admin can see secrets. Change the ones that matter if they shouldn't know them any more.")
	}
	return pv, nil
}

func runTeamRemove(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	return nil, p.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM users WHERE id=? AND role<>'owner'", targetID(target))
		return err
	})
}
