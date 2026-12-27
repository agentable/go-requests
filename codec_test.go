package requests_test

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/test-go/testify/require"

	"github.com/agentable/go-requests"
	"github.com/agentable/go-requests/yamlcodec"
)

type codecFixture struct {
	Name string `json:"name" xml:"name" yaml:"name"`
}

var errCodecRead = errors.New("codec read failed")

func TestCodecEncodeDefaultMarshalers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		encoder requests.Encoder
		want    string
	}{
		{name: "json", encoder: &requests.JSONEncoder{}, want: `{"name":"Jane"}`},
		{name: "xml", encoder: &requests.XMLEncoder{}, want: `<codecFixture><name>Jane</name></codecFixture>`},
		{name: "yaml", encoder: &yamlcodec.Encoder{}, want: "name: Jane\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reader, err := tc.encoder.Encode(codecFixture{Name: "Jane"})
			require.NoError(t, err)
			_, requiresClose := reader.(io.Closer)
			assert.False(t, requiresClose)
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(body))
		})
	}
}

func TestCodecEncodeWrapsMarshalErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		encoder requests.Encoder
	}{
		{name: "json", encoder: &requests.JSONEncoder{}},
		{name: "xml", encoder: &requests.XMLEncoder{}},
		{name: "yaml", encoder: &yamlcodec.Encoder{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := tc.encoder.Encode(make(chan string))
			assert.ErrorIs(t, err, requests.ErrEncodingFailed)
		})
	}
}

func TestCodecDecodeDefaultUnmarshalers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		decoder requests.Decoder
		body    string
	}{
		{name: "json", decoder: &requests.JSONDecoder{}, body: `{"name":"Jane"}`},
		{name: "xml", decoder: &requests.XMLDecoder{}, body: `<codecFixture><name>Jane</name></codecFixture>`},
		{name: "yaml", decoder: &yamlcodec.Decoder{}, body: "name: Jane\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var got codecFixture
			err := tc.decoder.Decode(strings.NewReader(tc.body), &got)
			require.NoError(t, err)
			assert.Equal(t, "Jane", got.Name)
		})
	}
}

func TestCodecDecodeReadErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		decoder requests.Decoder
	}{
		{name: "json", decoder: &requests.JSONDecoder{}},
		{name: "xml", decoder: &requests.XMLDecoder{}},
		{name: "yaml", decoder: &yamlcodec.Decoder{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.decoder.Decode(iotest.ErrReader(errCodecRead), &codecFixture{})
			assert.ErrorIs(t, err, errCodecRead)
		})
	}
}

func TestJSONDecoderTrailingReadError(t *testing.T) {
	t.Parallel()

	reader := io.MultiReader(strings.NewReader(`{"name":"Jane"}`), iotest.ErrReader(errCodecRead))
	var got codecFixture
	err := (&requests.JSONDecoder{}).Decode(reader, &got)
	assert.ErrorIs(t, err, errCodecRead)
}

func TestCodecDecodeUnmarshalErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		decoder requests.Decoder
		body    string
	}{
		{name: "json", decoder: &requests.JSONDecoder{}, body: `{`},
		{name: "xml", decoder: &requests.XMLDecoder{}, body: `<`},
		{name: "yaml", decoder: &yamlcodec.Decoder{}, body: `:`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.decoder.Decode(strings.NewReader(tc.body), &codecFixture{})
			require.Error(t, err)
		})
	}
}
