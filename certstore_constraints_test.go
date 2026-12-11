package sip

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"testing"
	"time"
)

func signWith(t *testing.T, ca *x509.Certificate, key any, tmpl *x509.Certificate) *x509.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &priv.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTheManagedCASignsOnlyForItsOwnNames(t *testing.T) {
	cert, err := CreateManagedCert(CertOptions{Dir: t.TempDir(), BindHost: "192.0.2.10"})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(cert.CertFile, cert.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	verify := func(leaf *x509.Certificate, name string) error {
		_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
		return err
	}
	server := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}

	if _, err := ca.Verify(x509.VerifyOptions{Roots: roots, DNSName: "localhost"}); err != nil {
		t.Fatalf("the CA does not verify as its own server certificate: %v", err)
	}
	inside := signWith(t, ca, pair.PrivateKey, &x509.Certificate{DNSNames: []string{"localhost"}, ExtKeyUsage: server})
	if err := verify(inside, "localhost"); err != nil {
		t.Fatalf("a leaf for one of the CA's own names does not verify: %v", err)
	}
	other := signWith(t, ca, pair.PrivateKey, &x509.Certificate{DNSNames: []string{"bank.example"}, ExtKeyUsage: server})
	if err := verify(other, "bank.example"); err == nil {
		t.Error("a leaf for another site verifies against the CA")
	}
	otherIP := signWith(t, ca, pair.PrivateKey, &x509.Certificate{IPAddresses: []net.IP{net.ParseIP("198.51.100.7")}, ExtKeyUsage: server})
	if err := verify(otherIP, "198.51.100.7"); err == nil {
		t.Error("a leaf for another address verifies against the CA")
	}
	if ca.MaxPathLen != 0 || !ca.MaxPathLenZero {
		t.Errorf("MaxPathLen = %d, zero = %v, want 0 and set", ca.MaxPathLen, ca.MaxPathLenZero)
	}
	if !ca.PermittedDNSDomainsCritical {
		t.Error("the name constraints are not critical")
	}
}
