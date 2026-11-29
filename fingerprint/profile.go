package fingerprint

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"slices"

	utls "github.com/refraction-networking/utls"

	"github.com/agentable/go-requests"
)

type profile struct {
	name      string
	helloID   utls.ClientHelloID
	tlsConfig *tls.Config
}

// Option configures a TLS fingerprint profile.
type Option func(*profile)

// WithTLSConfig captures a standard shallow clone for the uTLS handshake.
// Fingerprint presets control the supported groups sent in ClientHello; an
// explicit CurvePreferences value does not override the preset. Use the
// standard TLS transport when an explicit curve allowlist is required.
// A handshake with VerifyConnection set returns requests.ErrInvalidConfigValue.
func WithTLSConfig(config *tls.Config) Option {
	return func(p *profile) {
		if config == nil {
			p.tlsConfig = nil
			return
		}
		p.tlsConfig = config.Clone()
	}
}

// Chrome returns the Chrome TLS fingerprint preset provided by uTLS.
// The exact browser version is controlled by the uTLS dependency.
func Chrome(opts ...Option) requests.Profile {
	return Custom("Chrome", utls.HelloChrome_Auto, opts...)
}

// Firefox returns the Firefox TLS fingerprint preset provided by uTLS.
// The exact browser version is controlled by the uTLS dependency.
func Firefox(opts ...Option) requests.Profile {
	return Custom("Firefox", utls.HelloFirefox_Auto, opts...)
}

// Custom returns a TLS fingerprint profile for helloID.
func Custom(name string, helloID utls.ClientHelloID, opts ...Option) requests.Profile {
	p := profile{
		name:    name,
		helloID: helloID,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(&p)
	}
	if p.name == "" {
		p.name = helloName(helloID)
	}
	return p
}

func (p profile) Name() string {
	return p.name
}

func (p profile) Options() []requests.Option {
	return []requests.Option{p.configure}
}

func (p profile) configure(c *requests.Client) error {
	if c == nil {
		return fmt.Errorf("%w: client", requests.ErrInvalidConfigValue)
	}
	if isEmptyHelloID(p.helloID) {
		return fmt.Errorf("%w: hello id", requests.ErrInvalidConfigValue)
	}

	client := c.UnsafeHTTPClient()
	var transport *http.Transport
	switch current := client.Transport.(type) {
	case nil:
		transport = &http.Transport{}
		client.Transport = transport
	case *http.Transport:
		transport = current
	default:
		return fmt.Errorf("%w: expected *http.Transport, got %T", requests.ErrInvalidTransportType, current)
	}

	if p.tlsConfig != nil {
		if err := requests.WithTLSConfig(p.tlsConfig)(c); err != nil {
			return err
		}
	}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	ensureNextProtos(transport.TLSClientConfig)
	transport.ForceAttemptHTTP2 = true
	return requests.WithTLSHandshake(newTLSHandshake(p.helloID))(c)
}

func helloName(helloID utls.ClientHelloID) string {
	if isEmptyHelloID(helloID) {
		return "TLS"
	}
	return (&helloID).Str()
}

func isEmptyHelloID(helloID utls.ClientHelloID) bool {
	return helloID.Client == "" && helloID.Version == ""
}

func ensureNextProtos(config *tls.Config) {
	nextProtos := slices.Clone(config.NextProtos)
	if !slices.Contains(nextProtos, "h2") {
		nextProtos = slices.Insert(nextProtos, 0, "h2")
	}
	if !slices.Contains(nextProtos, "http/1.1") {
		nextProtos = append(nextProtos, "http/1.1")
	}
	config.NextProtos = nextProtos
}
