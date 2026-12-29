package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
)

// tlsRecordTypeHandshake is the TLS record content type byte (22) for a
// Handshake message such as ClientHello (RFC 5246 / RFC 8446).
const tlsRecordTypeHandshake = 0x16

var errIncompleteTLSConfig = errors.New("both --tls-cert and --tls-key must be provided")

// bufferedConn wraps a net.Conn so reads drain a bufio.Reader before reading
// from the underlying connection.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p) //nolint:wrapcheck
}

// loadTLSConfig builds a server TLS configuration when both certificate and
// private key paths are supplied. Returning (nil, nil) leaves TLS disabled.
func loadTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, errIncompleteTLSConfig
	}

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("cannot load TLS certificate: %w", err)
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// negotiateConnection peeks the first byte of an incoming connection when TLS
// is configured. If it looks like a TLS Handshake record, the connection is
// upgraded to TLS; otherwise it proceeds as plaintext Gopher.
func negotiateConnection(ctx context.Context, conn net.Conn, tlsConfig *tls.Config) (net.Conn, error) {
	if tlsConfig == nil {
		return conn, nil
	}

	br := bufio.NewReader(conn)
	firstByte, err := br.Peek(1)
	if err != nil {
		return nil, fmt.Errorf("cannot peek connection: %w", err)
	}

	bc := &bufferedConn{Conn: conn, r: br}
	if firstByte[0] == tlsRecordTypeHandshake {
		tlsConn := tls.Server(bc, tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("TLS handshake failed: %w", err)
		}
		return tlsConn, nil
	}

	return bc, nil
}
