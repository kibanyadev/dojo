package runnerapi

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"testing"
)

func TestTransportNeverUsesAProxy(t *testing.T) {
	c, err := NewClient("https://runner:8443", &tls.Config{RootCAs: x509.NewCertPool()})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := c.hc.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("transport %T proxy set: %v", c.hc.Transport, ok && tr.Proxy != nil)
	}
}
