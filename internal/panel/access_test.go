package panel

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCloudflareAccess(t *testing.T) {
	good, _ := rsa.GenerateKey(rand.Reader, 2048)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	b64 := base64.RawURLEncoding.EncodeToString
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kid": "k1", "kty": "RSA", "alg": "RS256", "n": b64(good.N.Bytes()), "e": b64(big.NewInt(int64(good.E)).Bytes())}}})
	}))
	defer srv.Close()
	sign := func(k *rsa.PrivateKey, head, claims map[string]any) string {
		h, _ := json.Marshal(head)
		c, _ := json.Marshal(claims)
		s := b64(h) + "." + b64(c)
		sum := sha256.Sum256([]byte(s))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
		return s + "." + b64(sig)
	}
	head := map[string]any{"alg": "RS256", "kid": "k1"}
	claims := func(change map[string]any) map[string]any {
		m := map[string]any{"iss": srv.URL, "aud": []string{"app-1"}, "exp": now() + 60, "nbf": now() - 5}
		for k, v := range change {
			m[k] = v
		}
		return m
	}
	c := newPanel(t, func(cfg *Config) { cfg.AccessURL, cfg.AccessAUD = srv.URL, "app-1" })
	c.want(200, "GET", "/healthz", nil)
	c.want(403, "GET", "/api/state", nil)
	try := func(want int, tok string) {
		t.Helper()
		c.head["Cf-Access-Jwt-Assertion"] = tok
		c.want(want, "GET", "/api/state", nil)
	}
	fine := sign(good, head, claims(nil))
	try(200, fine)
	try(200, sign(good, head, claims(map[string]any{"aud": "app-1"})))
	try(403, sign(other, head, claims(nil)))
	try(403, sign(good, map[string]any{"alg": "none", "kid": "k1"}, claims(nil)))
	try(403, sign(good, map[string]any{"alg": "RS256", "kid": "k2"}, claims(nil)))
	try(403, sign(good, head, claims(map[string]any{"aud": []string{"app-2"}})))
	try(403, sign(good, head, claims(map[string]any{"iss": "https://evil.example"})))
	try(403, sign(good, head, claims(map[string]any{"exp": now() - 1})))
	try(403, fine[:strings.LastIndex(fine, ".")]+".")
	try(403, "x.y.z")
}

func TestTagsAndLinks(t *testing.T) {
	c := newPanel(t, nil).setup()
	id := strings.Split(c.want(200, "POST", "/api/servers", map[string]string{"name": "web-1"}), `"`)
	var sid string
	for _, s := range id {
		if strings.HasPrefix(s, "srv_") {
			sid = s
		}
	}
	c.want(400, "PUT", "/api/tags", map[string]any{"kind": "server", "ref": sid, "tags": []string{"<b>"}})
	c.want(404, "PUT", "/api/tags", map[string]any{"kind": "server", "ref": "srv_none", "tags": []string{"x"}})
	c.want(200, "PUT", "/api/tags", map[string]any{"kind": "server", "ref": sid, "tags": []string{" Legacy", "eu", "legacy", ""}})
	if b := c.want(200, "GET", "/api/servers", nil); !strings.Contains(b, `"tags":["eu","legacy"]`) {
		t.Fatal(b)
	}

	c.want(200, "POST", "/api/products", map[string]string{"name": "Shop"})
	link := map[string]any{"environment": "production", "kind": "cluster", "ref": "c-1", "on": true}
	c.want(404, "POST", "/api/products/1/links", link)
	c.p.do.mu.Lock()
	c.p.do.data = doData{Databases: []DODatabase{{ID: "c-1", Name: "shop-pg"}}}
	c.p.do.mu.Unlock()
	c.want(200, "POST", "/api/products/1/links", link)
	c.want(200, "POST", "/api/products/1/links", link) // twice is fine
	if b := c.want(200, "GET", "/api/links", nil); strings.Count(b, `"name":"shop-pg"`) != 1 {
		t.Fatal(b)
	}
	link["on"] = false
	c.want(200, "POST", "/api/products/1/links", link)
	if b := c.want(200, "GET", "/api/links", nil); strings.TrimSpace(b) != "[]" && strings.TrimSpace(b) != "null" {
		t.Fatal(b)
	}
}
