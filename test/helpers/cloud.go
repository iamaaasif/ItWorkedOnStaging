package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/miekg/dns"
)

// cloud stands in for Cloudflare: its DNS API on one port, and a name server
// that really serves those records on another. Pebble, the test server of
// Let's Encrypt, checks names against that name server.

type record struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	TTL      int    `json:"ttl"`
	Proxied  bool   `json:"proxied"`
	Priority *int   `json:"priority,omitempty"`
	Comment  string `json:"comment"`
}

type cloud struct {
	mu   sync.Mutex
	list []record
	next int
	cert []byte // of the ACME server
}

const zone = "example.test"

func (c *cloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.URL.Path == "/cert" {
		_, _ = w.Write(c.cert)
		return
	}
	answer := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": code, "message": msg}}})
	}
	if r.Header.Get("Authorization") != "Bearer cf-good" {
		fail(403, "Invalid API Token")
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/zones")
	if !ok {
		fail(404, "no route")
		return
	}
	if path == "" {
		answer([]any{map[string]any{"id": "z1", "name": zone, "status": "active", "name_servers": []string{"ns.invalid"}}})
		return
	}
	if path == "/z1/settings/ssl" {
		answer(map[string]string{"value": "full"})
		return
	}
	id, ok := strings.CutPrefix(path, "/z1/dns_records")
	if !ok {
		fail(404, "no route")
		return
	}
	id = strings.TrimPrefix(id, "/")
	if id == "" && r.Method == "GET" {
		out := []record{}
		for _, x := range c.list {
			if n := r.URL.Query().Get("name"); n == "" || n == x.Name {
				out = append(out, x)
			}
		}
		if r.URL.Query().Get("page") != "1" {
			out = nil
		}
		answer(out)
		return
	}
	at := -1
	for i, x := range c.list {
		if x.ID == id {
			at = i
		}
	}
	if id != "" && at < 0 {
		fail(404, "Record does not exist.")
		return
	}
	var in record
	if r.Method != "DELETE" {
		b, _ := io.ReadAll(r.Body)
		if json.Unmarshal(b, &in) != nil || !strings.HasSuffix(in.Name, zone) {
			fail(400, "bad record")
			return
		}
		if in.Type == "TXT" && !strings.HasPrefix(in.Content, `"`) {
			fail(400, "TXT content must be quoted")
			return
		}
		for i, x := range c.list { // Cloudflare refuses these too
			if i != at && x.Name == in.Name && x.Type == "CNAME" {
				fail(400, "A CNAME record with that host already exists.")
				return
			}
		}
	}
	switch r.Method {
	case "POST":
		c.next++
		in.ID = "r" + strconv.Itoa(c.next)
		c.list = append(c.list, in)
		answer(in)
	case "PUT":
		in.ID = id
		c.list[at] = in
		answer(in)
	case "DELETE":
		c.list = append(c.list[:at], c.list[at+1:]...)
		answer(map[string]string{"id": id})
	default:
		fail(405, "no")
	}
}

func (c *cloud) dns(ptr string) dns.HandlerFunc {
	return func(w dns.ResponseWriter, q *dns.Msg) {
		c.mu.Lock()
		defer c.mu.Unlock()
		m := new(dns.Msg)
		m.SetReply(q)
		m.Authoritative = true
		name := strings.ToLower(strings.TrimSuffix(q.Question[0].Name, "."))
		h := dns.RR_Header{Name: q.Question[0].Name, Rrtype: q.Question[0].Qtype, Class: dns.ClassINET, Ttl: 0}
		known := false
		if h.Rrtype == dns.TypePTR {
			m.Answer = append(m.Answer, &dns.PTR{Hdr: h, Ptr: ptr + "."})
			known = true
		}
		for _, r := range c.list {
			if r.Name != name {
				continue
			}
			known = true
			if dns.StringToType[r.Type] != h.Rrtype {
				continue
			}
			text := r.Type + " " + r.Content
			if r.Type == "MX" {
				text = "MX " + strconv.Itoa(*r.Priority) + " " + r.Content + "."
			}
			rr, err := dns.NewRR(h.Name + " 0 IN " + text)
			if err != nil {
				log.Print(err)
				continue
			}
			m.Answer = append(m.Answer, rr)
		}
		if !known {
			m.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(m)
	}
}

// runCloud serves the API, the certificates and DNS.
func runCloud(api, acme, dnsAddr, ptr string) {
	ten := 10
	c := &cloud{next: 10, list: []record{ // what was there before the panel came
		{ID: "r1", Type: "A", Name: "taken." + zone, Content: "198.51.100.9", TTL: 1, Proxied: true},
		{ID: "r2", Type: "MX", Name: zone, Content: "old.mail.test", TTL: 1, Priority: &ten},
		{ID: "r3", Type: "TXT", Name: zone, Content: `"v=spf1 include:_spf.google.com ~all"`, TTL: 1},
	}}
	for _, n := range []string{"udp", "tcp"} {
		go func() { log.Fatal((&dns.Server{Addr: dnsAddr, Net: n, Handler: c.dns(ptr)}).ListenAndServe()) }()
	}
	os.Setenv("PEBBLE_VA_NOSLEEP", "1")
	l := log.New(io.Discard, "", 0)
	store := db.NewMemoryStore()
	authority := ca.New(l, store, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {ValidityPeriod: 90 * 86400}})
	front := wfe.New(l, store, va.New(l, 80, 443, true, dnsAddr, store), authority, []string{"pebble.test"}, true, false, 1, 1)
	mux := http.NewServeMux()
	mux.Handle("/", front.Handler())
	mux.Handle("/roots/", front.ManagementHandler())
	cert, key := selfSigned()
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		log.Fatal(err)
	}
	s := &http.Server{Addr: acme, Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}}}
	go func() { log.Fatal(s.ListenAndServeTLS("", "")) }()
	c.cert = cert
	log.Fatal(http.ListenAndServe(api, c))
}

func selfSigned() (cert, key []byte) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(0, 0, 9), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true}
	c, err := x509.CreateCertificate(rand.Reader, t, t, k.Public(), k)
	if err != nil {
		log.Fatal(err)
	}
	b, _ := x509.MarshalECPrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b})
}
