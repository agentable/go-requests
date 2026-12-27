// Package tlsdial binds a TLS handshake to a standard HTTP transport.
package tlsdial

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"reflect"
)

// Bind installs a TLS dialer that reads the transport's current settings.
// A cloned transport needs its own binding.
func Bind(transport *http.Transport, handshake func(context.Context, net.Conn, *tls.Config) (net.Conn, error), invalidConfig error) {
	if handshake == nil {
		transport.DialTLSContext = nil
		return
	}
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := dial(ctx, transport, network, addr)
		if err != nil {
			return nil, err
		}
		if nilConn(raw) {
			return nil, fmt.Errorf("%w: TLSHandshake dial connection", invalidConfig)
		}
		config := transport.TLSClientConfig.Clone()
		if config == nil {
			config = &tls.Config{}
		}
		if config.ServerName == "" {
			config.ServerName, _, _ = net.SplitHostPort(addr)
		}
		if timeout := transport.TLSHandshakeTimeout; timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		conn, err := handshake(ctx, raw, config)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && nilConn(conn) {
			err = fmt.Errorf("%w: TLSHandshake connection", invalidConfig)
		}
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
		return conn, nil
	}
}

func dial(ctx context.Context, transport *http.Transport, network, addr string) (net.Conn, error) {
	if transport.DialContext != nil {
		return transport.DialContext(ctx, network, addr)
	}
	if legacy := transport.Dial; legacy != nil { //nolint:staticcheck // Match net/http's precedence for legacy dialers.
		return legacy(network, addr)
	}
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

func nilConn(conn net.Conn) bool {
	switch v := reflect.ValueOf(conn); v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
