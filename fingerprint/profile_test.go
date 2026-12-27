package fingerprint

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	utls "github.com/refraction-networking/utls"
	"github.com/test-go/testify/require"

	"github.com/agentable/go-requests"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

var errUnusedRoundTrip = errors.New("unused round trip")

func TestChromeProfileSendsRequest(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client, err := requests.New(
		requests.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}),
		requests.WithProfile(Chrome()),
	)
	require.NoError(t, err)

	resp, err := client.Get(server.URL).Send(t.Context())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode())
	require.Equal(t, "ok", resp.String())
}

func TestFingerprintRejectsVerifyConnection(t *testing.T) {
	var requestsReceived atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestsReceived.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	serverTransport := server.Client().Transport.(*http.Transport)
	config := serverTransport.TLSClientConfig.Clone()
	config.VerifyConnection = func(tls.ConnectionState) error {
		return errors.New("test verification rejected the connection")
	}

	t.Run("managed profile", func(t *testing.T) {
		client, err := requests.New(
			requests.WithProfile(Chrome()),
			requests.WithTLSConfig(config),
		)
		require.NoError(t, err)

		_, err = client.Get(server.URL).Send(t.Context())
		if !errors.Is(err, requests.ErrInvalidConfigValue) {
			t.Fatalf("Send() error = %v, want ErrInvalidConfigValue", err)
		}
	})

	t.Run("standalone transport", func(t *testing.T) {
		transport := serverTransport.Clone()
		transport.TLSClientConfig = config.Clone()
		require.NoError(t, ConfigureTransport(transport, utls.HelloChrome_Auto))

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		require.NoError(t, err)
		response, err := (&http.Client{Transport: transport}).Do(req)
		if response != nil {
			_ = response.Body.Close()
		}
		if !errors.Is(err, requests.ErrInvalidConfigValue) {
			t.Fatalf("Do() error = %v, want ErrInvalidConfigValue", err)
		}
	})

	require.Equal(t, int64(0), requestsReceived.Load())
}

func TestProfileUsesDialContextSetAfterProfile(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	var called atomic.Bool
	dialer := &net.Dialer{}
	client, err := requests.New(
		requests.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}),
		requests.WithProfile(Chrome()),
		requests.WithDialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
			called.Store(true)
			return dialer.DialContext(ctx, network, addr)
		}),
	)
	require.NoError(t, err)

	_, err = client.Get(server.URL).Send(t.Context())
	require.NoError(t, err)
	require.True(t, called.Load())
}

func TestProfileUsesTLSConfigSetAfterProfile(t *testing.T) {
	tlsConfig := &tls.Config{
		ServerName: "example.com",
		NextProtos: []string{"acme-tls/1"},
	}
	client, err := requests.New(
		requests.WithProfile(Chrome()),
		requests.WithTLSConfig(tlsConfig),
	)
	require.NoError(t, err)

	transport, ok := client.UnsafeHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	require.False(t, transport.TLSClientConfig == tlsConfig)
	require.Equal(t, "example.com", transport.TLSClientConfig.ServerName)
	require.Len(t, transport.TLSClientConfig.NextProtos, 1)
	require.Equal(t, "acme-tls/1", transport.TLSClientConfig.NextProtos[0])
	require.NotNil(t, transport.DialTLSContext)
}

func TestProfileTLSDeliveryUsesDefaultConfigWhenNilIsSetAfterProfile(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)

	client, err := requests.New(
		requests.WithProfile(Chrome()),
		requests.WithTLSConfig(nil),
	)
	require.NoError(t, err)

	transport, ok := client.UnsafeHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, transport.TLSClientConfig)
	conn, err := transport.DialTLSContext(t.Context(), "tcp", "localhost:"+port)

	require.Nil(t, conn)
	require.Error(t, err)
}

func TestProfileTLSDeliveryUsesDefaultALPNWhenConfigIsSetAfterProfile(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client, err := requests.New(
		requests.WithProfile(Chrome()),
		requests.WithTLSConfig(&tls.Config{RootCAs: roots, ServerName: "example.com"}),
	)
	require.NoError(t, err)

	transport, ok := client.UnsafeHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	require.Empty(t, transport.TLSClientConfig.NextProtos)
	conn, err := transport.DialTLSContext(t.Context(), "tcp", "localhost:"+port)
	require.NoError(t, err)
	defer conn.Close() //nolint:errcheck // test cleanup closes the TLS connection

	tlsConn, ok := conn.(interface {
		ConnectionState() tls.ConnectionState
	})
	require.True(t, ok)
	require.Equal(t, "h2", tlsConn.ConnectionState().NegotiatedProtocol)
}

func TestProfilePreservesStandardTransportOptions(t *testing.T) {
	tests := []struct {
		name    string
		options []requests.Option
	}{
		{
			name: "proxy before profile",
			options: []requests.Option{
				requests.WithProxy("http://proxy.example.com:8080"),
				requests.WithProfile(Chrome()),
			},
		},
		{
			name: "proxy after profile",
			options: []requests.Option{
				requests.WithProfile(Chrome()),
				requests.WithProxy("http://proxy.example.com:8080"),
			},
		},
		{
			name: "session before profile",
			options: []requests.Option{
				requests.WithSession(),
				requests.WithProfile(Chrome()),
			},
		},
		{
			name: "session after profile",
			options: []requests.Option{
				requests.WithProfile(Chrome()),
				requests.WithSession(),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, err := requests.New(test.options...)
			require.NoError(t, err)

			transport, ok := client.UnsafeHTTPClient().Transport.(*http.Transport)
			require.True(t, ok)
			require.NotNil(t, transport.DialTLSContext)
			if strings.HasPrefix(test.name, "proxy") {
				require.NotNil(t, transport.Proxy)
			}
			if strings.HasPrefix(test.name, "session") {
				require.NotNil(t, client.UnsafeHTTPClient().Jar)
				require.NotNil(t, transport.TLSClientConfig.ClientSessionCache)
			}
		})
	}
}

func TestProfileRejectsCustomTransport(t *testing.T) {
	client, err := requests.New(
		requests.WithTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errUnusedRoundTrip
		})),
		requests.WithProfile(Chrome()),
	)

	require.Nil(t, client)
	require.True(t, errors.Is(err, requests.ErrInvalidTransportType))
}

func TestConfigureTransportRejectsNilTransport(t *testing.T) {
	err := ConfigureTransport(nil, utls.HelloChrome_Auto)

	require.True(t, errors.Is(err, requests.ErrInvalidConfigValue))
}

func TestConfigureTransportRejectsEmptyHelloID(t *testing.T) {
	err := ConfigureTransport(&http.Transport{}, utls.ClientHelloID{})

	require.True(t, errors.Is(err, requests.ErrInvalidConfigValue))
}

func TestConfigureTransportDialOrder(t *testing.T) {
	legacyErr := errors.New("legacy dial")
	contextErr := errors.New("context dial")
	transport := &http.Transport{}
	require.NoError(t, ConfigureTransport(transport, utls.HelloChrome_Auto))
	check := func(want error) {
		t.Helper()
		conn, err := transport.DialTLSContext(t.Context(), "tcp", "invalid-address")
		require.Nil(t, conn)
		require.True(t, errors.Is(err, want), "dial error = %v, want %v", err, want)
	}
	transport.Dial = func(string, string) (net.Conn, error) { return nil, legacyErr } //nolint:staticcheck // Exercise legacy fallback.
	check(legacyErr)
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, contextErr }
	check(contextErr)
	for _, conn := range []net.Conn{nil, (*net.TCPConn)(nil)} {
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
		check(requests.ErrInvalidConfigValue)
	}
}

func TestConfigureTransportHandshakeDeadline(t *testing.T) {
	for _, test := range []struct {
		name    string
		timeout time.Duration
		elapsed time.Duration
		want    error
	}{
		{"after dial", time.Second, 3 * time.Second, context.DeadlineExceeded},
		{"no extra deadline", 0, 4 * time.Second, context.Canceled},
		{"caller first", time.Hour, 4 * time.Second, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				timer := time.AfterFunc(4*time.Second, cancel)
				defer timer.Stop()
				raw, peer := net.Pipe()
				defer func() { _ = peer.Close() }()
				transport := &http.Transport{
					TLSHandshakeTimeout: test.timeout,
					DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
						time.Sleep(2 * time.Second)
						require.NoError(t, ctx.Err())
						return raw, nil
					},
				}
				require.NoError(t, ConfigureTransport(transport, utls.HelloChrome_Auto))
				start := time.Now()
				conn, err := transport.DialTLSContext(ctx, "tcp", "example.test:443")
				require.Nil(t, conn)
				require.True(t, errors.Is(err, test.want), "handshake error = %v", err)
				require.Equal(t, errors.Is(test.want, context.DeadlineExceeded), requests.IsTimeout(err))
				require.Equal(t, test.elapsed, time.Since(start))
				_, err = peer.Read(make([]byte, 1))
				require.True(t, errors.Is(err, io.EOF), "peer read = %v", err)
			})
		})
	}
}

func TestConfigureTransportCompletesTLSHandshake(t *testing.T) {
	serverName := make(chan string, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			serverName <- hello.ServerName
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, server.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
			ClientSessionCache: tls.NewLRUClientSessionCache(1),
		},
	}
	require.NoError(t, ConfigureTransport(transport, utls.HelloChrome_Auto))

	client := &http.Client{Transport: transport}
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	resp, err := client.Get("https://localhost:" + port)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck // test cleanup closes response body

	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, "localhost", <-serverName)
}

func TestConfigureTransportUsesNegotiatedHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Protocol", r.Proto)
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	require.NoError(t, ConfigureTransport(transport, utls.HelloChrome_Auto))

	resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Get(server.URL)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck // test cleanup closes response body

	require.Equal(t, "HTTP/2.0", resp.Proto)
	require.NotNil(t, resp.TLS)
	require.Equal(t, "h2", resp.TLS.NegotiatedProtocol)
	require.Equal(t, "HTTP/2.0", resp.Header.Get("X-Request-Protocol"))
}

func TestConfigureTransportUsesDefaultDialer(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	require.NoError(t, ConfigureTransport(transport, utls.HelloChrome_Auto))

	client := &http.Client{Transport: transport}
	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck // test cleanup closes response body
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestFirefoxProfileName(t *testing.T) {
	profile := Firefox()

	require.Equal(t, "Firefox", profile.Name())
}

func TestProfilesIgnoreNilOption(t *testing.T) {
	tests := []struct {
		name    string
		profile requests.Profile
	}{
		{name: "Chrome", profile: Chrome(nil)},
		{name: "Firefox", profile: Firefox(nil)},
		{name: "Custom", profile: Custom("Custom", utls.HelloChrome_Auto, nil)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, err := requests.New(requests.WithProfile(test.profile))

			require.NoError(t, err)
			require.NotNil(t, client)
		})
	}

	client, err := requests.New(requests.WithProfile(Chrome(
		nil,
		WithTLSConfig(&tls.Config{ServerName: "example.com"}),
	)))
	require.NoError(t, err)
	transport, ok := client.UnsafeHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	require.Equal(t, "example.com", transport.TLSClientConfig.ServerName)
}

func TestCustomProfileNameDefaultsToHelloID(t *testing.T) {
	profile := Custom("", utls.HelloChrome_Auto)

	require.True(t, strings.HasPrefix(profile.Name(), "Chrome-"))
}

func TestCustomEmptyHelloIDUsesTLSFallbackName(t *testing.T) {
	profile := Custom("", utls.ClientHelloID{})

	require.Equal(t, "TLS", profile.Name())
}

func TestCustomProfileRejectsEmptyHelloID(t *testing.T) {
	client, err := requests.New(requests.WithProfile(Custom("empty", utls.ClientHelloID{})))

	require.Nil(t, client)
	require.True(t, errors.Is(err, requests.ErrInvalidConfigValue))
}

func TestProfileWithTLSConfigConfiguresTransport(t *testing.T) {
	tlsConfig := &tls.Config{
		ServerName:   "example.com",
		NextProtos:   []string{"acme-tls/1"},
		Certificates: []tls.Certificate{{Certificate: [][]byte{{1, 2, 3}}}},
		RootCAs:      x509.NewCertPool(),
	}
	tlsConfig.Certificates[0].SupportedSignatureAlgorithms = []tls.SignatureScheme{tls.PKCS1WithSHA256}
	tlsConfig.Certificates[0].OCSPStaple = []byte{4, 5, 6}
	tlsConfig.Certificates[0].SignedCertificateTimestamps = [][]byte{{7, 8, 9}}
	tlsConfig.CurvePreferences = []tls.CurveID{tls.X25519}
	profile := Custom("custom", utls.HelloChrome_Auto, WithTLSConfig(tlsConfig))
	tlsConfig.ServerName = "mutated.example.com"
	client, err := requests.New(requests.WithProfile(profile))
	require.NoError(t, err)

	transport, ok := client.UnsafeHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	require.False(t, tlsConfig == transport.TLSClientConfig)
	require.Equal(t, "example.com", transport.TLSClientConfig.ServerName)
	require.Contains(t, transport.TLSClientConfig.NextProtos, "h2")
	require.Contains(t, transport.TLSClientConfig.NextProtos, "http/1.1")
	require.Contains(t, transport.TLSClientConfig.NextProtos, "acme-tls/1")
	require.True(t, transport.ForceAttemptHTTP2)
	require.NotNil(t, transport.DialTLSContext)
}

func TestProfileWithNilTLSConfigClearsEarlierProfileTLSOption(t *testing.T) {
	profile := Chrome(
		WithTLSConfig(&tls.Config{ServerName: "ignored.example.com"}),
		WithTLSConfig(nil),
	)
	client, err := requests.New(requests.WithProfile(profile))
	require.NoError(t, err)

	transport, ok := client.UnsafeHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	require.Empty(t, transport.TLSClientConfig.ServerName)
}

func TestConfigureTransportUsesTLSConfigForHandshake(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	_ = serverConn.Close()

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			ServerName:            "example.com",
			InsecureSkipVerify:    true,
			ClientSessionCache:    tls.NewLRUClientSessionCache(1),
			Certificates:          []tls.Certificate{{Certificate: [][]byte{{1, 2, 3}}}},
			CurvePreferences:      []tls.CurveID{tls.X25519},
			VerifyPeerCertificate: func([][]byte, [][]*x509.Certificate) error { return nil },
			RootCAs:               x509.NewCertPool(),
		},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	transport.TLSClientConfig.Certificates[0].SupportedSignatureAlgorithms = []tls.SignatureScheme{tls.PKCS1WithSHA256}
	transport.TLSClientConfig.Certificates[0].OCSPStaple = []byte{4, 5, 6}
	transport.TLSClientConfig.Certificates[0].SignedCertificateTimestamps = [][]byte{{7, 8, 9}}
	require.NoError(t, ConfigureTransport(transport, utls.HelloChrome_Auto))

	_, err := transport.DialTLSContext(t.Context(), "tcp", "example.com:443")

	require.Error(t, err)
}

func TestProfileDoesNotMutateInputTransport(t *testing.T) {
	input := &http.Transport{TLSClientConfig: &tls.Config{ServerName: "original"}}
	base, err := requests.New(requests.WithTransport(input))
	require.NoError(t, err)
	configured, err := requests.New(requests.WithTransport(input), requests.WithProfile(Chrome()))
	require.NoError(t, err)
	require.Nil(t, input.DialTLSContext)
	require.Nil(t, base.UnsafeHTTPClient().Transport.(*http.Transport).DialTLSContext)
	require.NotNil(t, configured.UnsafeHTTPClient().Transport.(*http.Transport).DialTLSContext)
	require.Equal(t, "original", input.TLSClientConfig.ServerName)
}

func TestProfileCloneUsesOwnDialer(t *testing.T) {
	var callsA, callsB atomic.Int32
	dialErr := errors.New("dial stopped")
	dialA := func(context.Context, string, string) (net.Conn, error) { callsA.Add(1); return nil, dialErr }
	dialB := func(context.Context, string, string) (net.Conn, error) { callsB.Add(1); return nil, dialErr }
	base, err := requests.New(requests.WithProfile(Chrome()), requests.WithDialContext(dialA))
	require.NoError(t, err)
	clone, err := base.Clone(requests.WithDialContext(dialB))
	require.NoError(t, err)
	_, err = clone.Get("https://example.test").Send(t.Context())
	require.True(t, errors.Is(err, dialErr))
	require.Equal(t, int32(0), callsA.Load())
	require.Equal(t, int32(1), callsB.Load())
	_, err = base.Get("https://example.test").Send(t.Context())
	require.True(t, errors.Is(err, dialErr))
	require.Equal(t, int32(1), callsA.Load())
	require.Equal(t, int32(1), callsB.Load())
	hc := base.AsHTTPClient()
	hc.Transport.(*http.Transport).DialContext = dialB
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.test", nil)
	require.NoError(t, err)
	_, err = hc.Do(req)
	require.True(t, errors.Is(err, dialErr))
	require.Equal(t, int32(1), callsA.Load())
	require.Equal(t, int32(2), callsB.Load())
}

func TestProfileCopiesUseOwnTLSConfig(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	for _, mode := range []string{"clone", "adapter"} {
		t.Run(mode, func(t *testing.T) {
			base, err := requests.New(requests.WithProfile(Chrome()), requests.WithTLSConfig(&tls.Config{RootCAs: x509.NewCertPool(), ServerName: "example.com"}))
			require.NoError(t, err)
			cfg := &tls.Config{RootCAs: roots, ServerName: "example.com"}
			if mode == "clone" {
				clone, err := base.Clone(requests.WithTLSConfig(cfg))
				require.NoError(t, err)
				_, err = clone.Get(server.URL).Send(t.Context())
				require.NoError(t, err)
			} else {
				hc := base.AsHTTPClient()
				hc.Transport.(*http.Transport).TLSClientConfig = cfg
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
				require.NoError(t, err)
				resp, err := hc.Do(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			}
			_, err = base.Get(server.URL).Send(t.Context())
			require.Error(t, err)
		})
	}
}

func TestProfileCopiesHaveIndependentPools(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	base, err := requests.New(requests.WithProfile(Chrome()), requests.WithTLSConfig(&tls.Config{RootCAs: roots}))
	require.NoError(t, err)
	for range 2 {
		_, err = base.Get(server.URL).Send(t.Context())
		require.NoError(t, err)
	}
	require.Equal(t, int32(1), connections.Load())
	clone, err := base.Clone()
	require.NoError(t, err)
	for range 2 {
		_, err = clone.Get(server.URL).Send(t.Context())
		require.NoError(t, err)
	}
	require.Equal(t, int32(2), connections.Load())
	hc := base.AsHTTPClient()
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		require.NoError(t, err)
		resp, err := hc.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
	require.Equal(t, int32(3), connections.Load())
}
