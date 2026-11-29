package fingerprint

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"

	utls "github.com/refraction-networking/utls"

	"github.com/agentable/go-requests"
)

// ConfigureTransport configures transport to use helloID for TLS handshakes.
// It binds to this exact transport. Apply it after the final Transport.Clone;
// reapply it on any later clone. For requests clients, use WithProfile after
// WithTransport or WithHTTPClient so managed clones rebind automatically.
// Fingerprint presets control the supported groups sent in ClientHello; an
// explicit CurvePreferences value does not override the preset. Use the
// standard TLS transport when an explicit curve allowlist is required.
// A handshake with VerifyConnection set returns requests.ErrInvalidConfigValue.
func ConfigureTransport(transport *http.Transport, helloID utls.ClientHelloID) error {
	if transport == nil {
		return fmt.Errorf("%w: transport", requests.ErrInvalidConfigValue)
	}
	if isEmptyHelloID(helloID) {
		return fmt.Errorf("%w: hello id", requests.ErrInvalidConfigValue)
	}

	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	ensureNextProtos(transport.TLSClientConfig)
	transport.ForceAttemptHTTP2 = true

	handshake := newTLSHandshake(helloID)
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialContext := transport.DialContext
		if dialContext == nil {
			dialer := &net.Dialer{}
			dialContext = dialer.DialContext
		}
		rawConn, err := dialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}

		config := &tls.Config{}
		if transport.TLSClientConfig != nil {
			config = transport.TLSClientConfig.Clone()
		}
		if config.ServerName == "" {
			config.ServerName, _, _ = net.SplitHostPort(addr)
		}
		conn, err := handshake(ctx, rawConn, config)
		if err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		return conn, nil
	}
	return nil
}

func newTLSHandshake(helloID utls.ClientHelloID) func(context.Context, net.Conn, *tls.Config) (net.Conn, error) {
	sessionCache := sync.OnceValue(func() utls.ClientSessionCache { return utls.NewLRUClientSessionCache(0) })
	return func(ctx context.Context, raw net.Conn, config *tls.Config) (net.Conn, error) {
		if config.VerifyConnection != nil {
			return nil, fmt.Errorf("%w: VerifyConnection requires the standard TLS transport", requests.ErrInvalidConfigValue)
		}
		converted := utlsConfig(config)
		if config.ClientSessionCache != nil {
			converted.ClientSessionCache = sessionCache()
		}
		conn := utls.UClient(raw, converted, helloID)
		if err := conn.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		return &tlsConnection{UConn: conn}, nil
	}
}

type tlsConnection struct {
	*utls.UConn
}

func (c *tlsConnection) ConnectionState() tls.ConnectionState {
	state := c.UConn.ConnectionState()
	return tls.ConnectionState{
		Version:                     state.Version,
		HandshakeComplete:           state.HandshakeComplete,
		DidResume:                   state.DidResume,
		CipherSuite:                 state.CipherSuite,
		NegotiatedProtocol:          state.NegotiatedProtocol,
		ServerName:                  state.ServerName,
		PeerCertificates:            state.PeerCertificates,
		VerifiedChains:              state.VerifiedChains,
		SignedCertificateTimestamps: state.SignedCertificateTimestamps,
		OCSPResponse:                state.OCSPResponse,
		TLSUnique:                   state.TLSUnique,
		ECHAccepted:                 state.ECHAccepted,
	}
}

func utlsConfig(config *tls.Config) *utls.Config {
	if config == nil {
		config = &tls.Config{}
	}
	clone := config.Clone()

	return &utls.Config{
		Time:                        clone.Time,
		Certificates:                utlsCertificates(clone.Certificates),
		VerifyPeerCertificate:       clone.VerifyPeerCertificate,
		RootCAs:                     clone.RootCAs,
		NextProtos:                  slices.Clone(clone.NextProtos),
		ServerName:                  clone.ServerName,
		InsecureSkipVerify:          clone.InsecureSkipVerify,
		CipherSuites:                slices.Clone(clone.CipherSuites),
		SessionTicketsDisabled:      clone.SessionTicketsDisabled,
		MinVersion:                  clone.MinVersion,
		MaxVersion:                  clone.MaxVersion,
		CurvePreferences:            convertSlice[utls.CurveID](clone.CurvePreferences),
		DynamicRecordSizingDisabled: clone.DynamicRecordSizingDisabled,
		Renegotiation:               utls.RenegotiationSupport(clone.Renegotiation),
		KeyLogWriter:                clone.KeyLogWriter,
	}
}

func utlsCertificates(certs []tls.Certificate) []utls.Certificate {
	if len(certs) == 0 {
		return nil
	}
	converted := make([]utls.Certificate, len(certs))
	for i, cert := range certs {
		converted[i] = utls.Certificate{
			Certificate:                  cloneByteSlices(cert.Certificate),
			PrivateKey:                   cert.PrivateKey,
			SupportedSignatureAlgorithms: convertSlice[utls.SignatureScheme](cert.SupportedSignatureAlgorithms),
			OCSPStaple:                   slices.Clone(cert.OCSPStaple),
			SignedCertificateTimestamps:  cloneByteSlices(cert.SignedCertificateTimestamps),
			Leaf:                         cert.Leaf,
		}
	}
	return converted
}

func convertSlice[To, From ~uint16](values []From) []To {
	if len(values) == 0 {
		return nil
	}
	converted := make([]To, len(values))
	for i, value := range values {
		converted[i] = To(value)
	}
	return converted
}

func cloneByteSlices(values [][]byte) [][]byte {
	if values == nil {
		return nil
	}
	cloned := make([][]byte, len(values))
	for i, value := range values {
		cloned[i] = slices.Clone(value)
	}
	return cloned
}
