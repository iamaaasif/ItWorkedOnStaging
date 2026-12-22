package panel

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// access checks that a request came through Cloudflare Access: that service
// signs a short-lived token for everyone it lets in. This is a second fence in
// front of the panel's own login, not a replacement for it.
type access struct {
	url, aud string // https://team.cloudflareaccess.com, and the application's AUD tag

	mu   sync.Mutex
	keys map[string]*rsa.PublicKey
	at   time.Time
}

func (a *access) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	age := time.Since(a.at)
	if k := a.keys[kid]; k != nil && age < 6*time.Hour {
		return k, nil
	} else if age < 30*time.Second { // made-up key names can't make us ask all the time
		return nil, errors.New("unknown key")
	}
	a.at = time.Now()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", a.url+"/cdn-cgi/access/certs", nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var got struct {
		Keys []struct{ Kid, Kty, N, E string }
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&got); err != nil || res.StatusCode != 200 {
		return nil, fmt.Errorf("cloudflare access keys: %s, %w", res.Status, err)
	}
	next := map[string]*rsa.PublicKey{}
	for _, k := range got.Keys {
		n, e1 := base64.RawURLEncoding.DecodeString(k.N)
		e, e2 := base64.RawURLEncoding.DecodeString(k.E)
		if k.Kty != "RSA" || e1 != nil || e2 != nil || len(n) < 256 || len(e) == 0 || len(e) > 4 {
			continue
		}
		next[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	a.keys = next
	if k := next[kid]; k != nil {
		return k, nil
	}
	return nil, errors.New("unknown key")
}

func (a *access) check(r *http.Request) error {
	tok := r.Header.Get("Cf-Access-Jwt-Assertion")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || len(tok) > 16<<10 {
		return errors.New("no token")
	}
	raw := make([][]byte, 3)
	for i := range parts {
		var err error
		if raw[i], err = base64.RawURLEncoding.DecodeString(parts[i]); err != nil {
			return err
		}
	}
	var head struct{ Alg, Kid string }
	if err := json.Unmarshal(raw[0], &head); err != nil {
		return err
	}
	if head.Alg != "RS256" {
		return errors.New("unexpected algorithm")
	}
	key, err := a.key(r.Context(), head.Kid)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], raw[2]); err != nil {
		return err
	}
	var c struct {
		Iss      string
		Aud      json.RawMessage
		Exp, Nbf int64
	}
	if err := json.Unmarshal(raw[1], &c); err != nil {
		return err
	}
	var aud []string
	if json.Unmarshal(c.Aud, &aud) != nil {
		aud = make([]string, 1)
		_ = json.Unmarshal(c.Aud, &aud[0])
	}
	t := now()
	switch {
	case c.Iss != a.url:
		return errors.New("another team's token")
	case a.aud == "" || !slices.Contains(aud, a.aud):
		return errors.New("a token for another application")
	case t >= c.Exp || t < c.Nbf-60:
		return errors.New("the token has expired")
	}
	return nil
}
