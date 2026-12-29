package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type testCertificate struct {
	certFile     string
	keyFile      string
	serverConfig *tls.Config
	clientConfig *tls.Config
}

func generateTestCert(t *testing.T) testCertificate {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}

	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}

	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write cert file: %v", err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}

	serverCfg, err := loadTLSConfig(certFile, keyFile)
	if err != nil {
		t.Fatalf("load generated TLS config: %v", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("append generated cert to pool failed")
	}

	clientCfg := &tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS12,
	}

	return testCertificate{
		certFile:     certFile,
		keyFile:      keyFile,
		serverConfig: serverCfg,
		clientConfig: clientCfg,
	}
}

func TestLoadTLSConfig(t *testing.T) {
	t.Parallel()

	tc := generateTestCert(t)

	t.Run("disabled when both empty", func(t *testing.T) {
		t.Parallel()

		cfg, err := loadTLSConfig("", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg != nil {
			t.Fatalf("expected nil config, got %v", cfg)
		}
	})

	t.Run("error when only cert provided", func(t *testing.T) {
		t.Parallel()

		if _, err := loadTLSConfig(tc.certFile, ""); !errors.Is(err, errIncompleteTLSConfig) {
			t.Fatalf("expected errIncompleteTLSConfig, got %v", err)
		}
	})

	t.Run("error when only key provided", func(t *testing.T) {
		t.Parallel()

		if _, err := loadTLSConfig("", tc.keyFile); !errors.Is(err, errIncompleteTLSConfig) {
			t.Fatalf("expected errIncompleteTLSConfig, got %v", err)
		}
	})

	t.Run("error on missing files", func(t *testing.T) {
		t.Parallel()

		missing := filepath.Join(t.TempDir(), "missing.pem")
		if _, err := loadTLSConfig(missing, missing); err == nil {
			t.Fatal("expected error for missing files, got nil")
		}
	})

	t.Run("valid cert and key", func(t *testing.T) {
		t.Parallel()

		cfg, err := loadTLSConfig(tc.certFile, tc.keyFile)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg == nil || len(cfg.Certificates) != 1 {
			t.Fatalf("expected 1 loaded certificate, got %+v", cfg)
		}
		if cfg.MinVersion != tls.VersionTLS12 {
			t.Fatalf("expected MinVersion TLS 1.2, got %d", cfg.MinVersion)
		}
	})
}

func TestNegotiateConnection(t *testing.T) {
	t.Parallel()

	tc := generateTestCert(t)

	t.Run("nil tlsConfig returns original connection", func(t *testing.T) {
		t.Parallel()

		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		got, err := negotiateConnection(context.Background(), server, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != server {
			t.Fatal("expected original connection when TLS is disabled")
		}
	})

	t.Run("immediate EOF returns io.EOF", func(t *testing.T) {
		t.Parallel()

		server, client := net.Pipe()
		defer server.Close()
		if err := client.Close(); err != nil {
			t.Fatalf("close client: %v", err)
		}

		_, err := negotiateConnection(context.Background(), server, tc.serverConfig)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("expected io.EOF, got %v", err)
		}
	})

	t.Run("plaintext requests preserve first byte without blocking", func(t *testing.T) {
		t.Parallel()

		cases := []string{"\n", "\r\n", "/hello.txt\r\n"}
		for _, payload := range cases {
			server, client := net.Pipe()
			errCh := make(chan error, 1)
			go func() {
				_, writeErr := io.WriteString(client, payload)
				_ = client.Close()
				errCh <- writeErr
			}()

			conn, err := negotiateConnection(context.Background(), server, tc.serverConfig)
			if err != nil {
				_ = server.Close()
				t.Fatalf("payload %q: unexpected error: %v", payload, err)
			}

			got, readErr := io.ReadAll(conn)
			_ = conn.Close()
			if readErr != nil {
				t.Fatalf("payload %q: read failed: %v", payload, readErr)
			}
			if writeErr := <-errCh; writeErr != nil {
				t.Fatalf("payload %q: write failed: %v", payload, writeErr)
			}
			if string(got) != payload {
				t.Fatalf("payload mismatch: got %q, want %q", string(got), payload)
			}
		}
	})

	t.Run("TLS handshake upgrades connection", func(t *testing.T) {
		t.Parallel()

		server, client := net.Pipe()
		defer server.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		clientErrCh := make(chan error, 1)
		go func() {
			tlsClient := tls.Client(client, tc.clientConfig.Clone())
			defer tlsClient.Close()

			if err := tlsClient.HandshakeContext(ctx); err != nil {
				clientErrCh <- err
				return
			}
			_, err := io.WriteString(tlsClient, "ping\r\n")
			clientErrCh <- err
		}()

		conn, err := negotiateConnection(ctx, server, tc.serverConfig)
		if err != nil {
			t.Fatalf("negotiate TLS: %v", err)
		}
		defer conn.Close()

		tlsConn, ok := conn.(*tls.Conn)
		if !ok {
			t.Fatalf("expected *tls.Conn, got %T", conn)
		}
		if !tlsConn.ConnectionState().HandshakeComplete {
			t.Fatal("expected completed TLS handshake")
		}

		got, err := io.ReadAll(conn)
		if err != nil {
			t.Fatalf("read over TLS: %v", err)
		}
		if err := <-clientErrCh; err != nil {
			t.Fatalf("client TLS error: %v", err)
		}
		if string(got) != "ping\r\n" {
			t.Fatalf("TLS payload mismatch: got %q, want %q", string(got), "ping\r\n")
		}
	})

	t.Run("invalid TLS record fails handshake", func(t *testing.T) {
		t.Parallel()

		server, client := net.Pipe()
		defer server.Close()

		go func() {
			_, _ = client.Write([]byte{tlsRecordTypeHandshake, 0x03, 0x01, 0x00, 0x02, 0xff, 0xff})
			_ = client.Close()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		if _, err := negotiateConnection(ctx, server, tc.serverConfig); err == nil {
			t.Fatal("expected TLS handshake error, got nil")
		}
	})
}

func startTestServer(t *testing.T, dir string, tlsConfig *tls.Config) string {
	t.Helper()

	origRoot, origHost, origPort := root, hostname, port

	ctx, cancel := context.WithCancel(context.Background())
	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatalf("listen: %v", err)
	}

	host, boundPort, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		cancel()
		_ = ln.Close()
		t.Fatalf("split addr: %v", err)
	}

	root = dir
	hostname = host
	port = boundPort

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				handleConnection(ctx, c, tlsConfig)
			}(conn)
		}
	}()

	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		wg.Wait()
		root, hostname, port = origRoot, origHost, origPort
	})

	return ln.Addr().String()
}

func roundTrip(conn net.Conn, selector string) (string, error) {
	if _, err := io.WriteString(conn, selector); err != nil {
		return "", fmt.Errorf("write selector: %w", err)
	}
	data, err := io.ReadAll(conn)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	return string(data), nil
}

func fetchPlaintext(addr, selector string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("plaintext dial: %w", err)
	}
	defer conn.Close()

	return roundTrip(conn, selector)
}

func fetchTLS(addr, selector string, baseCfg *tls.Config, tlsVersion uint16) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg := baseCfg.Clone()
	cfg.MinVersion = tlsVersion
	cfg.MaxVersion = tlsVersion

	d := tls.Dialer{Config: cfg}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("TLS dial: %w", err)
	}
	defer conn.Close()

	return roundTrip(conn, selector)
}

func queryPlaintext(t *testing.T, addr, selector string) string {
	t.Helper()

	data, err := fetchPlaintext(addr, selector)
	if err != nil {
		t.Fatalf("plaintext query %q: %v", selector, err)
	}
	return data
}

func queryTLS(t *testing.T, addr, selector string, baseCfg *tls.Config, tlsVersion uint16) string {
	t.Helper()

	data, err := fetchTLS(addr, selector, baseCfg, tlsVersion)
	if err != nil {
		t.Fatalf("TLS 0x%x query %q: %v", tlsVersion, selector, err)
	}
	return data
}

func TestHandleConnectionOpportunisticTLS(t *testing.T) {
	dir := t.TempDir()
	const greeting = "hello from gopherspace\n"
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte(greeting), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gophermap"), []byte("Welcome to nibbled\n*\n"), 0o600); err != nil {
		t.Fatalf("write gophermap: %v", err)
	}

	tc := generateTestCert(t)
	addr := startTestServer(t, dir, tc.serverConfig)

	t.Run("plaintext root menu and file on TLS-enabled port", func(t *testing.T) {
		menu := queryPlaintext(t, addr, "\r\n")
		if !strings.Contains(menu, "iWelcome to nibbled\r\n") || !strings.Contains(menu, "0hello.txt\thello.txt\t") {
			t.Fatalf("unexpected plaintext menu: %q", menu)
		}

		body := queryPlaintext(t, addr, "hello.txt\r\n")
		if body != greeting {
			t.Fatalf("plaintext file mismatch: got %q, want %q", body, greeting)
		}
	})

	t.Run("TLS 1.2 and TLS 1.3 on the same port", func(t *testing.T) {
		for _, ver := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			menu := queryTLS(t, addr, "\r\n", tc.clientConfig, ver)
			if !strings.Contains(menu, "iWelcome to nibbled\r\n") || !strings.Contains(menu, "0hello.txt\thello.txt\t") {
				t.Fatalf("TLS 0x%x unexpected menu: %q", ver, menu)
			}

			body := queryTLS(t, addr, "hello.txt\r\n", tc.clientConfig, ver)
			if body != greeting {
				t.Fatalf("TLS 0x%x file mismatch: got %q, want %q", ver, body, greeting)
			}
		}
	})

	t.Run("concurrent mixed plaintext and TLS clients", func(t *testing.T) {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			useTLS := i%2 == 0
			wg.Add(1)
			go func() {
				defer wg.Done()
				var (
					body string
					err  error
				)
				if useTLS {
					body, err = fetchTLS(addr, "hello.txt\r\n", tc.clientConfig, tls.VersionTLS13)
				} else {
					body, err = fetchPlaintext(addr, "hello.txt\r\n")
				}
				if err != nil {
					t.Errorf("concurrent query (tls=%v) failed: %v", useTLS, err)
					return
				}
				if body != greeting {
					t.Errorf("concurrent response mismatch: got %q, want %q", body, greeting)
				}
			}()
		}
		wg.Wait()
	})

	t.Run("server stays healthy after EOF and invalid TLS handshake", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var d net.Dialer
		eofConn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			t.Fatalf("dial EOF conn: %v", err)
		}
		_ = eofConn.Close()

		badConn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			t.Fatalf("dial bad TLS conn: %v", err)
		}
		_, _ = badConn.Write([]byte{tlsRecordTypeHandshake, 0x03, 0x01, 0x00, 0x01, 0xff})
		_ = badConn.Close()

		if body := queryPlaintext(t, addr, "hello.txt\r\n"); body != greeting {
			t.Fatalf("plaintext after bad clients: got %q, want %q", body, greeting)
		}
		if body := queryTLS(t, addr, "hello.txt\r\n", tc.clientConfig, tls.VersionTLS13); body != greeting {
			t.Fatalf("TLS after bad clients: got %q, want %q", body, greeting)
		}
	})
}

func TestHandleConnectionPlaintextOnly(t *testing.T) {
	dir := t.TempDir()
	const greeting = "plaintext only\n"
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte(greeting), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	addr := startTestServer(t, dir, nil)
	if body := queryPlaintext(t, addr, "hello.txt\r\n"); body != greeting {
		t.Fatalf("plaintext-only response mismatch: got %q, want %q", body, greeting)
	}
}
