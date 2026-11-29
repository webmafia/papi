package internal

import (
	"fmt"
	"strconv"
	"unsafe"

	"github.com/webmafia/papi/internal/oas"
	"github.com/webmafia/papi/openapi"
)

// Webhook is shared with the OpenAPI encoder without exposing a document-authoring API.
type Webhook = oas.Webhook[openapi.Schema]

// AddWebhookToDocument registers documentation for a typed sender. Requires OpenAPI 3.1.
func AddWebhookToDocument(doc *openapi.Document, webhook Webhook) error {
	d := (*document)(unsafe.Pointer(doc))
	if d.version != "3.1.0" {
		return fmt.Errorf("webhooks require OpenAPI 3.1")
	}
	if webhook.Name == "" || webhook.Id == "" || webhook.SuccessStatus < 200 || webhook.SuccessStatus > 299 {
		return fmt.Errorf("invalid webhook definition")
	}
	if _, exists := d.webhooks[webhook.Name]; exists {
		return fmt.Errorf("duplicate webhook: %s", webhook.Name)
	}
	for _, operations := range d.paths {
		for _, op := range operations {
			if op.Id == webhook.Id {
				return fmt.Errorf("duplicate operation ID: %s", webhook.Id)
			}
		}
	}
	for _, existing := range d.webhooks {
		if existing.Id == webhook.Id {
			return fmt.Errorf("duplicate operation ID: %s", webhook.Id)
		}
	}
	if webhook.TokenHeader != "" {
		// A generated name must also be a valid components/securitySchemes key.
		name := ""
		for _, c := range webhook.Name {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' {
				name += string(c)
			}
		}
		base := name + "Token"
		webhook.Security = base
		for suffix := 2; ; suffix++ {
			exists := false
			for _, scheme := range d.securitySchemes {
				if scheme.SchemeName == webhook.Security {
					exists = true
					break
				}
			}
			if !exists {
				break
			}
			webhook.Security = base + strconv.Itoa(suffix)
		}
		if err := doc.AddSecurityScheme(openapi.SecurityScheme{
			SchemeName: webhook.Security,
			Type:       "apiKey", In: "header", Name: webhook.TokenHeader,
			Description: "Shared token configured for this subscription.",
		}); err != nil {
			return err
		}
	}
	if d.webhooks == nil {
		d.webhooks = make(map[string]Webhook)
	}
	d.webhooks[webhook.Name] = webhook
	return nil
}
