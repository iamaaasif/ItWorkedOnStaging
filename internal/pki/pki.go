// Package pki is the panel's private certificate authority. It signs one
// certificate for the panel's agent port and one per enrolled server.
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

const (
	AgentCertLife = 365 * 24 * time.Hour
	RenewBefore   = 60 * 24 * time.Hour
)

type CA struct {
	cert   *x509.Certificate
	key    *ecdsa.PrivateKey
	Server tls.Certificate
	Pin    string // base64 SHA-256 of the server's public key, as curl wants it
}

// Open loads the authority from dir, creating it on first use. host is the name
// or address agents dial.
func Open(dir, host string) (*CA, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ca := &CA{}
	var err error
	if ca.key, err = loadOrCreateKey(filepath.Join(dir, "ca.key")); err != nil {
		return nil, err
	}
	certFile := filepath.Join(dir, "ca.crt")
	if b, rerr := os.ReadFile(certFile); rerr == nil {
		if ca.cert, err = ParseCert(b); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(rerr) {
		return nil, rerr
	} else {
		t := &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: "ItWorkedOnStaging agent CA"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(20, 0, 0),
			IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, t, t, &ca.key.PublicKey, ca.key)
		if err != nil {
			return nil, err
		}
		if ca.cert, err = x509.ParseCertificate(der); err != nil {
			return nil, err
		}
		if err := os.WriteFile(certFile, EncodeCert(der), 0o644); err != nil {
			return nil, err
		}
	}
	// The server key is kept so that the pin in install commands stays valid.
	// Its certificate is made fresh at every start.
	sk, err := loadOrCreateKey(filepath.Join(dir, "server.key"))
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(5, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		t.IPAddresses = []net.IP{ip}
	} else {
		t.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, t, ca.cert, &sk.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	ca.Server = tls.Certificate{Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: sk}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	ca.Pin = Pin(leaf)
	return ca, nil
}

func (ca *CA) CertPEM() []byte { return EncodeCert(ca.cert.Raw) }

func (ca *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return p
}

// SignAgent turns a signing request into a client certificate for one server.
// Only the public key is taken from the request; the name is the panel's.
func (ca *CA) SignAgent(csrPEM []byte, serverID string) (certPEM []byte, serialHex string, err error) {
	bl, _ := pem.Decode(csrPEM)
	if bl == nil {
		return nil, "", errors.New("no certificate request")
	}
	csr, err := x509.ParseCertificateRequest(bl.Bytes)
	if err != nil {
		return nil, "", err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, "", err
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, "", errors.New("agent key must be ECDSA P-256")
	}
	t := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: serverID},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(AgentCertLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, t, ca.cert, pub, ca.key)
	if err != nil {
		return nil, "", err
	}
	return EncodeCert(der), t.SerialNumber.Text(16), nil
}

// Nobody makes a certificate that no name fits, for a server that has to show
// something before it can say no.
func Nobody() (certPEM, keyPEM []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "nobody.invalid"}, NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().AddDate(30, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	return EncodeCert(der), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), err
}

// NewAgentKey makes a key pair and a signing request on the server itself, so
// the private key never travels.
func NewAgentKey() (keyPEM, csrPEM []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}), nil
}

func Pin(c *x509.Certificate) string {
	h := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(h[:])
}

func ParseCert(b []byte) (*x509.Certificate, error) {
	bl, _ := pem.Decode(b)
	if bl == nil {
		return nil, errors.New("no certificate in file")
	}
	return x509.ParseCertificate(bl.Bytes)
}

func EncodeCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		panic(err)
	}
	return n
}

func loadOrCreateKey(file string) (*ecdsa.PrivateKey, error) {
	b, err := os.ReadFile(file)
	if err == nil {
		bl, _ := pem.Decode(b)
		if bl == nil {
			return nil, errors.New(file + " holds no key")
		}
		k, err := x509.ParsePKCS8PrivateKey(bl.Bytes)
		if err != nil {
			return nil, err
		}
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New(file + " is not an ECDSA key")
		}
		return ec, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	return k, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600)
}
