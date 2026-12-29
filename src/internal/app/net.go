package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

// Asked directly when the DNS of the home or the device does not work.
var publicDNS = []string{"9.9.9.9:53", "1.1.1.1:53"}

// internet makes connections that also work with a broken DNS or a clock that is
// behind.
type internet struct {
	roots       *x509.CertPool // nil: those of the image
	dateSkipped atomic.Bool    // the last certificate was only right on a later date
}

// client only talks to the host of this address.
func (i *internet) client(address string) (*http.Client, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext:         dial,
			TLSHandshakeTimeout: 15 * time.Second,
			DisableKeepAlives:   true,
			TLSClientConfig: &tls.Config{
				ServerName: host,
				MinVersion: tls.VersionTLS12,
				// Go checks nothing then, so all checks are in VerifyConnection
				InsecureSkipVerify: true,
				VerifyConnection: func(state tls.ConnectionState) error {
					skipped, err := verify(state.PeerCertificates, host, i.roots, time.Now())
					if err == nil {
						i.dateSkipped.Store(skipped)
					}
					return err
				},
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// verify does the normal checks. A device without a battery for its clock can
// start in the past, and has to reach us before its clock is right. So it also
// accepts a certificate that is only valid later, and says so. An expired one is
// refused, as anywhere else.
func verify(chain []*x509.Certificate, host string, roots *x509.CertPool, now time.Time) (dateSkipped bool, err error) {
	if len(chain) == 0 || host == "" {
		return false, errors.New("no certificate or no name to check")
	}
	options := x509.VerifyOptions{DNSName: host, Roots: roots, CurrentTime: now, Intermediates: x509.NewCertPool()}
	for _, c := range chain[1:] {
		options.Intermediates.AddCert(c)
	}
	if _, err = chain[0].Verify(options); err == nil {
		return false, nil
	}
	if !now.Before(chain[0].NotBefore) {
		return false, err
	}
	// Everything has to be right at the moment it was made
	options.CurrentTime = chain[0].NotBefore
	if _, otherwise := chain[0].Verify(options); otherwise != nil {
		return false, err
	}
	return true, nil
}

func dial(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, address)
	var noName *net.DNSError
	if !errors.As(err, &noName) {
		return conn, err
	}
	return (&net.Dialer{Timeout: 15 * time.Second, Resolver: publicResolver}).DialContext(ctx, network, address)
}

var publicResolver = &net.Resolver{PreferGo: true, Dial: dialPublicDNS()}

func dialPublicDNS() func(context.Context, string, string) (net.Conn, error) {
	var next atomic.Uint32
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		// Go tries again when there is no answer, and gets the other one then
		server := publicDNS[int(next.Add(1))%len(publicDNS)]
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, server)
	}
}

// internetWorks is for when we can't know it from calling our own service.
func internetWorks(ctx context.Context) bool {
	for _, server := range publicDNS {
		if conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", server); err == nil {
			conn.Close()
			return true
		}
	}
	return false
}
