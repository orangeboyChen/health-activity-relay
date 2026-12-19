package trainingmcp_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Serve synthetic CIMD over TLS at the real hostname inside this test's
// HTTP tunnel. The container receives only the temporary test trust anchor.
func oauthMetadataFixture(t *testing.T) (string, http.HandlerFunc) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"chatgpt.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "cimd-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	metadata := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if "https://"+r.Host+r.URL.Path != chatGPTClientID || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		writeJSON(t, w, map[string]any{
			"client_id": chatGPTClientID, "redirect_uris": []string{chatGPTURL},
			"token_endpoint_auth_method":            "private_key_jwt",
			"token_endpoint_auth_methods_supported": []string{"none", "private_key_jwt"},
			"response_types":                        []string{"code"},
			"grant_types":                           []string{"authorization_code", "refresh_token"},
		})
	}))
	metadata.Config.SetKeepAlivesEnabled(false)
	metadata.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}}
	metadata.StartTLS()
	t.Cleanup(metadata.Close)

	return ca, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "chatgpt.com:443" {
			http.Error(w, "unexpected CIMD target", http.StatusBadRequest)
			return
		}
		upstream, err := net.DialTimeout("tcp", metadata.Listener.Addr().String(), time.Second)
		if err != nil {
			http.Error(w, "CIMD fixture unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("start CIMD fixture tunnel: %v", err)
			return
		}
		defer conn.Close()
		if _, err := fmt.Fprint(buffered, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buffered.Flush() != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(upstream, buffered)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(conn, upstream)
		_ = conn.Close()
		<-done
	}
}
