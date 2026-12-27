package yamlcodec_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/test-go/testify/require"

	"github.com/agentable/go-requests"
	"github.com/agentable/go-requests/yamlcodec"
)

func TestWithYAMLEncoder(t *testing.T) {
	// Define a test schema
	type yamlTestSchema struct {
		Message string `yaml:"message"`
		Status  bool   `yaml:"status"`
	}

	// Mock server to check the received YAML
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var received yamlTestSchema
		err := yaml.NewDecoder(r.Body).Decode(&received)
		assert.NoError(t, err)
		assert.Equal(t, "Test message", received.Message)
		assert.True(t, received.Status)
	}))
	defer server.Close()

	client, err := requests.New(
		requests.WithBaseURL(server.URL),
		requests.WithYAMLEncoder(&yamlcodec.Encoder{MarshalFunc: yaml.Marshal}),
	)
	require.NoError(t, err)

	// Data to marshal and send
	data := yamlTestSchema{
		Message: "Test message",
		Status:  true,
	}

	// Marshal and send the data
	resp, err := client.Post("/").YAML(&data).Send(context.Background())
	assert.NoError(t, err)
	assert.NotNil(t, resp)
}

func TestWithYAMLDecoder(t *testing.T) {
	// Define a test schema
	type yamlTestSchema struct {
		Message string `yaml:"message"`
		Status  bool   `yaml:"status"`
	}

	// Mock server to send YAML data
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = fmt.Fprintln(w, "message: Response message\nstatus: true")
	}))
	defer server.Close()

	client, err := requests.New(
		requests.WithBaseURL(server.URL),
		requests.WithYAMLDecoder(&yamlcodec.Decoder{
			DecodeFunc: func(r io.Reader, v any) error {
				return yaml.NewDecoder(r).Decode(v)
			},
		}),
	)
	require.NoError(t, err)

	// Fetch and attempt to unmarshal the data
	resp, err := client.Get("/").Send(context.Background())
	assert.NoError(t, err)

	var result yamlTestSchema
	err = resp.Decode(&result)
	assert.NoError(t, err)
	assert.Equal(t, "Response message", result.Message)
	assert.True(t, result.Status)
}

func TestResponseDecodesStructuredYAMLMediaType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.example+yaml")
		_, _ = fmt.Fprint(w, "message: hello\n")
	}))
	defer server.Close()

	client, err := requests.New(requests.WithBaseURL(server.URL), requests.WithYAMLDecoder(&yamlcodec.Decoder{}))
	require.NoError(t, err)
	resp, err := client.Get("/").Send(t.Context())
	require.NoError(t, err)

	assert.True(t, resp.IsYAML())
	var decoded map[string]string
	require.NoError(t, resp.Decode(&decoded))
	assert.Equal(t, "hello", decoded["message"])
}

func TestResponseDecodeYAML(t *testing.T) {
	type yamlTestResponse struct {
		Message string `yaml:"message"`
		Status  bool   `yaml:"status"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		yml := `---
message: This is a YAML response
status: true
`
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = fmt.Fprint(w, yml)
	}))
	defer server.Close()

	client, err := requests.New(requests.WithBaseURL(server.URL), requests.WithYAMLDecoder(&yamlcodec.Decoder{}))
	require.NoError(t, err)
	resp, err := client.Get("/test-yaml").Send(context.Background())
	assert.NoError(t, err)

	var yamlResponse yamlTestResponse
	err = resp.Decode(&yamlResponse)
	assert.NoError(t, err)
	assert.Equal(t, "This is a YAML response", yamlResponse.Message)
	assert.True(t, yamlResponse.Status)
}
