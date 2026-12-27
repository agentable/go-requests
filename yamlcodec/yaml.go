// Package yamlcodec provides optional YAML support for go-requests.
package yamlcodec

import (
	"bytes"
	"fmt"
	"io"

	"github.com/goccy/go-yaml"

	"github.com/agentable/go-requests"
)

// Encoder handles encoding of YAML data.
type Encoder struct {
	MarshalFunc func(v any) ([]byte, error) // MarshalFunc marshals a value into YAML.
}

// Encode marshals the provided value into YAML format.
func (e *Encoder) Encode(v any) (io.Reader, error) {
	marshal := yaml.Marshal
	if e.MarshalFunc != nil {
		marshal = e.MarshalFunc
	}

	data, err := marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", requests.ErrEncodingFailed, err)
	}
	return bytes.NewReader(data), nil
}

// Decoder handles decoding of YAML data.
type Decoder struct {
	DecodeFunc func(r io.Reader, v any) error // DecodeFunc decodes YAML data into a value.
}

// Decode decodes YAML data from the reader into the provided value.
func (d *Decoder) Decode(r io.Reader, v any) error {
	if d.DecodeFunc != nil {
		return d.DecodeFunc(r, v)
	}

	if err := yaml.NewDecoder(r).Decode(v); err != nil {
		return fmt.Errorf("failed to decode YAML: %w", err)
	}
	return nil
}
