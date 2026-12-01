package runnerapi

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"time"
)

func load(caFile, certFile, keyFile string) (*x509.CertPool, tls.Certificate, time.Time, error) {
	caPEM, err := os.ReadFile(caFile) //nolint:gosec // path comes from the service config
	if err != nil {
		return nil, tls.Certificate{}, time.Time{}, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, tls.Certificate{}, time.Time{}, fmt.Errorf("%s holds no certificate", caFile)
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, tls.Certificate{}, time.Time{}, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, tls.Certificate{}, time.Time{}, err
	}
	return pool, pair, leaf.NotAfter, nil
}

// ServerConfig is the runner's listener config: TLS 1.3 only, a client certificate signed by the
// CA is required, and its name must be dojo-api. It also returns when the runner's own certificate
// expires, for the log and the health response.
func ServerConfig(caFile, certFile, keyFile string) (*tls.Config, time.Time, error) {
	pool, pair, exp, err := load(caFile, certFile, keyFile)
	if err != nil {
		return nil, time.Time{}, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || cs.PeerCertificates[0].Subject.CommonName != ClientName {
				return errors.New("client certificate name is not " + ClientName)
			}
			return nil
		},
	}, exp, nil
}

// ClientConfig is the API's config: TLS 1.3 only, the server verified against the CA and the name
// "runner", the API's own certificate presented.
func ClientConfig(caFile, certFile, keyFile string) (*tls.Config, time.Time, error) {
	pool, pair, exp, err := load(caFile, certFile, keyFile)
	if err != nil {
		return nil, time.Time{}, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, RootCAs: pool, ServerName: ServerName}, exp, nil
}
