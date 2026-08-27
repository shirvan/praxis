package orchestrator

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const webhookRequestTimeout = 30 * time.Second

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// validateWebhookEndpoint performs the checks that do not require network I/O.
// DNS answers are validated again by the transport immediately before dialing.
func validateWebhookEndpoint(rawURL string) (*url.URL, error) {
	endpoint, err := url.ParseRequestURI(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid webhook URL: %w", err)
	}
	if endpoint.User != nil {
		return nil, fmt.Errorf("webhook URL must not contain user information")
	}
	if endpoint.Hostname() == "" {
		return nil, fmt.Errorf("webhook URL must include a host")
	}

	switch strings.ToLower(endpoint.Scheme) {
	case "https":
		if address, parseErr := netip.ParseAddr(endpoint.Hostname()); parseErr == nil && !isPublicWebhookAddress(address) {
			return nil, fmt.Errorf("webhook URL resolves to a non-public address")
		}
	case "http":
		if !isExplicitLoopbackHost(endpoint.Hostname()) {
			return nil, fmt.Errorf("webhook URL must use HTTPS (HTTP is allowed only for localhost development endpoints)")
		}
	default:
		return nil, fmt.Errorf("webhook URL must use HTTPS")
	}

	return endpoint, nil
}

func isExplicitLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" {
		return true
	}
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
}

// isPublicWebhookAddress rejects address classes that can reach local,
// operator, or cloud-provider control planes. Shared carrier-grade NAT space is
// rejected explicitly because netip.Addr.IsPrivate does not classify it as
// private.
func isPublicWebhookAddress(address netip.Addr) bool {
	address = address.Unmap()
	return address.IsGlobalUnicast() &&
		!address.IsPrivate() &&
		!address.IsLoopback() &&
		!address.IsLinkLocalUnicast() &&
		!sharedAddressSpace.Contains(address)
}

func newWebhookHTTPClient(rawURL string) (*http.Client, error) {
	endpoint, err := validateWebhookEndpoint(rawURL)
	if err != nil {
		return nil, err
	}
	allowLoopback := endpoint.Scheme == "http" && isExplicitLoopbackHost(endpoint.Hostname())
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}

	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(address)
			if splitErr != nil {
				return nil, fmt.Errorf("validate webhook address %q: %w", address, splitErr)
			}
			resolved, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if lookupErr != nil {
				return nil, fmt.Errorf("resolve webhook host %q: %w", host, lookupErr)
			}

			var lastErr error
			for _, candidate := range resolved {
				candidate = candidate.Unmap()
				allowed := isPublicWebhookAddress(candidate)
				if allowLoopback {
					// Plain HTTP is a local-development exception only. A poisoned
					// localhost resolution must never turn it into a public request.
					allowed = candidate.IsLoopback()
				}
				if !allowed {
					lastErr = fmt.Errorf("webhook host %q resolved to blocked address %s", host, candidate)
					continue
				}
				connection, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.String(), port))
				if dialErr == nil {
					return connection, nil
				}
				lastErr = dialErr
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("webhook host %q resolved to no usable addresses", host)
			}
			return nil, lastErr
		},
		ForceAttemptHTTP2: true,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		ResponseHeaderTimeout: 15 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}

	return &http.Client{
		Transport: transport,
		Timeout:   webhookRequestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}
