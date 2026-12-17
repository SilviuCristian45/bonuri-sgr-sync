package docs

import _ "embed"

// OpenAPISpec contains the embedded OpenAPI 3.0.3 YAML specification for /v1/openapi.yaml and /docs.
//
//go:embed openapi.yaml
var OpenAPISpec []byte
