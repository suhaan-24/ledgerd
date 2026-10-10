// Package api holds the public contract of ledgerd: the OpenAPI spec and the
// Swagger UI assets that render it. Both are embedded into the binary, so
// GET /docs works from the distroless image with no files on disk and no
// frontend build step.
//
// (The HTTP handlers live in internal/api; import this package with an alias,
// e.g. apispec, to avoid the name clash.)
package api

import "embed"

// OpenAPI is the raw api/openapi.yaml document.
//
//go:embed openapi.yaml
var OpenAPI []byte

// SwaggerUI holds the vendored swagger-ui-dist files plus our index.html and
// init.js, rooted at "swagger-ui/".
//
//go:embed swagger-ui
var SwaggerUI embed.FS
