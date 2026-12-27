package requests

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	"golang.org/x/net/http2"

	"github.com/agentable/go-requests/internal/tlsdial"
)

func cloneHTTPClient(client *http.Client, handshake tlsHandshakeFunc, sharedPool bool) *http.Client {
	clone := *client
	if transport, ok := client.Transport.(*http.Transport); ok && !sharedPool {
		copied := transport.Clone()
		if handshake != nil {
			tlsdial.Bind(copied, handshake, ErrInvalidConfigValue)
		}
		clone.Transport = copied
	}
	return &clone
}

// CloseIdleConnections closes idle connections in the client's own standard
// transport. It leaves active requests, the shared default transport and
// borrowed transports alone. The client remains usable.
func (c *Client) CloseIdleConnections() {
	c.mu.RLock()
	transport, _ := c.httpClient.Transport.(*http.Transport)
	shared := c.sharedPool
	c.mu.RUnlock()

	if transport != nil && !shared {
		transport.CloseIdleConnections()
	}
}

// ensureTransport returns the client's transport as *http.Transport, creating one if needed.
// Must be called with c.mu held.
func (c *Client) ensureTransport() (*http.Transport, error) {
	if c.sharedPool {
		return nil, fmt.Errorf("%w: cannot configure a shared transport", ErrInvalidTransportType)
	}
	if c.httpClient.Transport == nil {
		baseline, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, fmt.Errorf("%w: expected default *http.Transport, got %T", ErrInvalidTransportType, http.DefaultTransport)
		}
		c.httpClient.Transport = baseline.Clone()
		c.baseDial = baseline.DialContext
	}
	transport, ok := c.httpClient.Transport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("%w: expected *http.Transport, got %T", ErrInvalidTransportType, c.httpClient.Transport)
	}
	return transport, nil
}

// setHTTPClient replaces the underlying HTTP client.
func (c *Client) setHTTPClient(httpClient *http.Client, sharedPool bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.httpClient = cloneHTTPClient(httpClient, nil, sharedPool)
	c.resetTransportConfig(sharedPool)
}

// setDefaultTransport replaces the underlying transport.
func (c *Client) setDefaultTransport(transport http.RoundTripper) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if standard, ok := transport.(*http.Transport); ok {
		transport = standard.Clone()
	}
	c.httpClient.Transport = transport
	c.resetTransportConfig(false)
}

func (c *Client) resetTransportConfig(sharedPool bool) {
	c.sharedPool = sharedPool
	c.tlsHandshake = nil
	c.dialConfig = dialConfig{}
	if transport, ok := c.httpClient.Transport.(*http.Transport); ok {
		c.baseDial = transport.DialContext
	}
}

func (c *Client) configureHTTP2() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.enableHTTP2Locked()
}

func (c *Client) enableHTTP2Locked() error {
	transport, err := c.ensureTransport()
	if err != nil {
		return err
	}
	return configureHTTP2Transport(transport)
}

func configureHTTP2Transport(transport *http.Transport) error {
	if isHTTP2Configured(transport) {
		ensureHTTP2NextProtos(transport)
		transport.ForceAttemptHTTP2 = true
		return nil
	}

	if transport.Protocols == nil {
		transport.Protocols = new(http.Protocols)
		transport.Protocols.SetHTTP1(true)
	}
	transport.Protocols.SetHTTP2(true)
	ensureHTTP2NextProtos(transport)
	transport.ForceAttemptHTTP2 = true
	return nil
}

func isHTTP2Configured(transport *http.Transport) bool {
	if transport.Protocols != nil && transport.Protocols.HTTP2() {
		return true
	}
	if transport.TLSNextProto == nil {
		return false
	}
	_, ok := transport.TLSNextProto[http2.NextProtoTLS]
	return ok
}

func ensureHTTP2NextProtos(transport *http.Transport) {
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	if !slices.Contains(transport.TLSClientConfig.NextProtos, http2.NextProtoTLS) {
		transport.TLSClientConfig.NextProtos = slices.Concat(
			[]string{http2.NextProtoTLS},
			transport.TLSClientConfig.NextProtos,
		)
	}
	if !slices.Contains(transport.TLSClientConfig.NextProtos, "http/1.1") {
		transport.TLSClientConfig.NextProtos = append(transport.TLSClientConfig.NextProtos, "http/1.1")
	}
}

func (c *Client) applyTransport(fn func(*http.Transport)) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	transport, err := c.ensureTransport()
	if err != nil {
		return err
	}
	fn(transport)
	return nil
}

type dialContextFunc func(context.Context, string, string) (net.Conn, error)

// Keep the original dialer separate so changing a timeout never stacks deadlines.
type dialConfig struct {
	baseDial    dialContextFunc
	dialContext dialContextFunc
	dialTimeout time.Duration
	resolver    *net.Resolver
	localAddr   net.Addr
}

func (c *Client) configureDial(update func(*dialConfig)) error {
	return c.applyTransport(func(transport *http.Transport) {
		update(&c.dialConfig)
		dial := c.dialContext
		if dial == nil {
			dial = c.baseDial
			if c.resolver != nil || c.localAddr != nil {
				dial = (&net.Dialer{Resolver: c.resolver, LocalAddr: c.localAddr}).DialContext
			}
		}
		timeout := c.dialTimeout
		if timeout == 0 || (dial == nil && transport.Dial != nil) { //nolint:staticcheck // Keep legacy Dial until final validation.
			transport.DialContext = dial
			return
		}
		if dial == nil {
			dial = (&net.Dialer{}).DialContext
		}
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return dial(ctx, network, addr)
		}
	})
}

type tlsHandshakeFunc func(context.Context, net.Conn, *tls.Config) (net.Conn, error)

func (c *Client) setTLSHandshake(handshake tlsHandshakeFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	transport, err := c.ensureTransport()
	if err != nil {
		return err
	}
	c.tlsHandshake = handshake
	transport.DialTLS = nil //nolint:staticcheck // Clearing both hooks prevents fallback to an old TLS dialer.
	tlsdial.Bind(transport, handshake, ErrInvalidConfigValue)
	return nil
}
