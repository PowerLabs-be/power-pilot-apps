package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// authority makes certificates for the tests.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newAuthority(t *testing.T) authority {
	a := authority{}
	a.cert, a.key = a.make(t, "", time.Now().AddDate(-10, 0, 0), time.Now().AddDate(10, 0, 0))
	return a
}

func (a authority) make(t *testing.T, name string, from, to time.Time) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "test " + name},
		NotBefore: from, NotAfter: to, BasicConstraintsValid: true,
	}
	parent, signer := template, key
	if name == "" {
		template.IsCA, template.KeyUsage = true, x509.KeyUsageCertSign
	} else {
		template.DNSNames = []string{name}
		parent, signer = a.cert, a.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func TestCertificates(t *testing.T) {
	ours, other := newAuthority(t), newAuthority(t)
	past, now, future := time.Now().AddDate(-1, 0, 0), time.Now(), time.Now().AddDate(1, 0, 0)
	for name, test := range map[string]struct {
		from        authority
		host        string
		start, end  time.Time
		ok, skipped bool
	}{
		"good":                       {ours, "localhost", past, future, true, false},
		"clock behind":               {ours, "localhost", now.AddDate(0, 1, 0), future, true, true},
		"expired":                    {ours, "localhost", past, now.AddDate(0, -1, 0), false, false},
		"other name":                 {ours, "evil.example", past, future, false, false},
		"other name and date":        {ours, "evil.example", now.AddDate(0, 1, 0), future, false, false},
		"unknown authority":          {other, "localhost", past, future, false, false},
		"unknown authority and date": {other, "localhost", now.AddDate(0, 1, 0), future, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			cert, key := test.from.make(t, test.host, test.start, test.end)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hi") }))
			server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}}
			server.Config.ErrorLog = quiet
			server.StartTLS()
			defer server.Close()

			roots := x509.NewCertPool()
			roots.AddCert(ours.cert)
			i := &internet{roots: roots}
			address := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
			client, err := i.client(address)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Get(address)
			if err == nil {
				response.Body.Close()
			}
			if (err == nil) != test.ok {
				t.Errorf("error: %v", err)
			}
			if i.dateSkipped.Load() != test.skipped {
				t.Errorf("date skipped: %t", i.dateSkipped.Load())
			}
		})
	}
}

// Core can ask everybody for a certificate that we don't have, and then refuses
// us. That is an answer too.
func TestAnswerOfCore(t *testing.T) {
	picky := func(version uint16) *httptest.Server {
		s := httptest.NewUnstartedServer(http.NotFoundHandler())
		s.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: version, MaxVersion: version}
		s.Config.ErrorLog = quiet
		s.StartTLS()
		return s
	}
	hanging, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hanging.Close()
	go func() {
		for {
			conn, err := hanging.Accept()
			if err != nil {
				return
			}
			time.AfterFunc(50*time.Millisecond, func() { conn.Close() })
		}
	}()
	plain, tls12, tls13 := httptest.NewServer(http.NotFoundHandler()), picky(tls.VersionTLS12), picky(tls.VersionTLS13)
	defer plain.Close()
	defer tls12.Close()
	defer tls13.Close()
	for name, test := range map[string]struct {
		address net.Addr
		ssl, up bool
	}{
		"an error page":            {plain.Listener.Addr(), false, true},
		"wants a certificate":      {tls13.Listener.Addr(), true, true},
		"the same, with TLS 1.2":   {tls12.Listener.Addr(), true, true},
		"listens but says nothing": {hanging.Addr(), false, false},
		"the same, with TLS":       {hanging.Addr(), true, false},
	} {
		conn, err := net.Dial("tcp", test.address.String())
		if err != nil {
			t.Fatal(err)
		}
		if up := answers(conn, test.ssl); up != test.up {
			t.Errorf("%s: %t", name, up)
		}
		conn.Close()
	}
}

// The certificate in the middle also has a date
func TestIntermediate(t *testing.T) {
	root := newAuthority(t)
	middle := authority{}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "middle"}, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
		NotBefore: time.Now().AddDate(-2, 0, 0), NotAfter: time.Now().AddDate(0, -1, 0), BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, root.cert, key.Public(), root.key)
	if err != nil {
		t.Fatal(err)
	}
	middle.cert, _ = x509.ParseCertificate(der)
	middle.key = key
	leaf, _ := middle.make(t, "a.example", time.Now().AddDate(-1, 0, 0), time.Now().AddDate(1, 0, 0))
	roots := x509.NewCertPool()
	roots.AddCert(root.cert)
	chain := []*x509.Certificate{leaf, middle.cert}
	if _, err := verify(chain, "a.example", roots, time.Now()); err == nil {
		t.Error("accepted an expired one")
	}
	behind := leaf.NotBefore.AddDate(-5, 0, 0)
	if skipped, err := verify(chain, "a.example", roots, behind); err != nil || !skipped {
		t.Errorf("skipped %t, %v", skipped, err)
	}
	if _, err := verify(chain, "b.example", roots, behind); err == nil {
		t.Error("accepted another name")
	}
	if _, err := verify(chain, "", roots, behind); err == nil {
		t.Error("accepted no name")
	}
}

func TestBrokenDNS(t *testing.T) {
	// A DNS server that always says 192.0.2.1
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	asked := make(chan bool, 10)
	go func() {
		buffer := make([]byte, 512)
		for {
			n, from, err := server.ReadFrom(buffer)
			if err != nil {
				return
			}
			asked <- true
			question := buffer[12 : n-0]
			end := strings.IndexByte(string(question), 0) + 5
			reply := append([]byte{buffer[0], buffer[1], 0x81, 0x80, 0, 1, 0, 1, 0, 0, 0, 0}, question[:end]...)
			if question[end-3] != 1 { // only A has an answer
				reply[7] = 0
			} else {
				reply = append(reply, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
			}
			server.WriteTo(reply, from)
		}
	}()
	real := publicDNS
	publicDNS = []string{server.LocalAddr().String()}
	defer func() { publicDNS = real }()

	web := httptest.NewServer(http.NotFoundHandler())
	defer web.Close()
	_, port, _ := net.SplitHostPort(web.Listener.Addr().String())
	// .invalid exists nowhere, so the normal way fails
	conn, err := dial(context.Background(), "tcp", net.JoinHostPort("lifeline.invalid", port))
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if len(asked) == 0 {
		t.Error("did not ask the public DNS")
	}
}
