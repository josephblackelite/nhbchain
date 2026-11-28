package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"nhbchain/network"
	lendingserver "nhbchain/services/lending/server"
)

// serverConfigFor is the lending server's configuration for cfg. It carries NO API token: the clients' token is read
// from LEND_API_TOKEN by the server's own authentication, and the secret the daemon presents to the node is never one
// of the tokens its clients may use (ledger PL-EXT-100).
func serverConfigFor(cfg Config, logger *slog.Logger) lendingserver.Config {
	return lendingserver.Config{
		TLSCertFile:      cfg.TLSCertFile,
		TLSKeyFile:       cfg.TLSKeyFile,
		TLSClientCAFile:  cfg.TLSClientCAFile,
		AllowInsecure:    cfg.AllowInsecure,
		MTLSRequired:     cfg.MTLSRequired,
		AllowedClientCNs: cfg.AllowedClientCNs,
		RateLimitPerMin:  cfg.RateLimitPerMin,
		Logger:           logger,
	}
}

// credentialSeparation refuses a configuration in which the clients' API token equals a secret the daemon uses towards
// the node (the shared secret or the node bearer token): such a value would open both doors, so whoever is given the one
// holds the other (ledger PL-EXT-100). An empty API token (mTLS only) is fine.
func credentialSeparation(cfg Config, apiToken string) error {
	api := strings.TrimSpace(apiToken)
	if api == "" {
		return nil
	}
	if secret := strings.TrimSpace(cfg.SharedSecretValue); secret != "" && api == secret {
		return fmt.Errorf("LEND_API_TOKEN is the same value as LEND_SHARED_SECRET: the secret presented to the node must not also be a client token")
	}
	if bearer := strings.TrimSpace(cfg.NodeRPCToken); bearer != "" && api == bearer {
		return fmt.Errorf("LEND_API_TOKEN is the same value as LEND_NODE_RPC_TOKEN: the node credential must not also be a client token")
	}
	return nil
}

func buildServerCredentials(certPath, keyPath, clientCAPath string, mtlsRequired bool) (credentials.TransportCredentials, bool, error) {
	certPath = strings.TrimSpace(certPath)
	keyPath = strings.TrimSpace(keyPath)
	clientCAPath = strings.TrimSpace(clientCAPath)

	if certPath == "" || keyPath == "" {
		return nil, false, fmt.Errorf("server certificate and key are required")
	}

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, false, fmt.Errorf("load server certificate: %w", err)
	}

	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}

	var clientPool *x509.CertPool
	if clientCAPath != "" {
		pem, err := os.ReadFile(clientCAPath)
		if err != nil {
			return nil, false, fmt.Errorf("read client ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, false, fmt.Errorf("parse client ca: invalid pem data")
		}
		clientPool = pool
		tlsCfg.ClientCAs = pool
	}

	mtlsEnabled := false
	switch {
	case mtlsRequired:
		if clientPool == nil {
			return nil, false, fmt.Errorf("client ca bundle required for mtls")
		}
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		mtlsEnabled = true
	case clientPool != nil:
		tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
	default:
		tlsCfg.ClientAuth = tls.NoClientCert
	}

	return credentials.NewTLS(tlsCfg), mtlsEnabled, nil
}

func newAuthInterceptors(auth network.Authenticator) (grpc.UnaryServerInterceptor, grpc.StreamServerInterceptor) {
	unary := func(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if auth != nil {
			if err := auth.Authorize(ctx); err != nil {
				return nil, err
			}
		}
		return handler(ctx, req)
	}
	stream := func(srv interface{}, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if auth != nil {
			if err := auth.Authorize(ss.Context()); err != nil {
				return err
			}
		}
		return handler(srv, ss)
	}
	return unary, stream
}
