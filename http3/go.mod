module github.com/agentable/go-requests/http3

go 1.27.5

require (
	github.com/agentable/go-requests v0.1.64
	github.com/google/go-cmp v0.7.0
	github.com/quic-go/quic-go v0.67.0
	github.com/test-go/testify v1.1.4
)

require (
	github.com/google/go-querystring v1.2.0 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

retract v0.1.61 // Requires a dependency unavailable to public consumers.
