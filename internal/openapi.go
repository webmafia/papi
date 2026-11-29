package internal

import (
	"fmt"
	"unsafe"

	"github.com/webmafia/papi/internal/oas"
	"github.com/webmafia/papi/openapi"
)

// Must be synchronized with `openapi.Document`.
type document struct {
	_               openapi.Info
	_               []openapi.Server
	paths           openapi.Paths
	securitySchemes []openapi.SecurityScheme
	version         string
	webhooks        map[string]oas.Webhook[openapi.Schema]
}

func AddOperationToDocument(doc *openapi.Document, path string, op *openapi.Operation) (err error) {
	d := (*document)(unsafe.Pointer(doc))
	for _, webhook := range d.webhooks {
		if webhook.Id == op.Id {
			return fmt.Errorf("duplicate operation ID: %s", op.Id)
		}
	}
	return d.paths.AddOperation(path, op)
}
