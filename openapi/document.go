package openapi

import (
	"fmt"

	jsoniter "github.com/json-iterator/go"
	"github.com/webmafia/papi/internal/iterate"
	"github.com/webmafia/papi/internal/oas"
)

const (
	version30 = "3.0.0"
	version31 = "3.1.0"
)

type Document struct {
	info            Info
	servers         []Server
	paths           Paths
	securitySchemes []SecurityScheme
	version         string
	webhooks        map[string]oas.Webhook[Schema]
}

// Create a new OpenAPI root document that is ready to be used in the API service.
// Uses OpenAPI 3.0 by default. Use SetVersion to select another supported version.
func NewDocument(info Info, servers ...Server) *Document {
	return &Document{
		info:    info,
		servers: servers,
		paths:   make(Paths),
		version: version30,
	}
}

// Set the OpenAPI version to "3.0" or "3.1" during startup, before encoding the document.
// Raw schemas must use the selected version's schema syntax.
// Unsupported versions return an error without changing the document.
func (doc *Document) SetVersion(version string) error {
	switch version {
	case "3.0":
		if len(doc.webhooks) != 0 {
			return fmt.Errorf("webhooks require OpenAPI 3.1")
		}
		doc.version = version30
	case "3.1":
		doc.version = version31
	default:
		return fmt.Errorf("unsupported OpenAPI version: %q", version)
	}
	return nil
}

func (doc *Document) NumOperations() int {
	return len(doc.paths) + len(doc.webhooks)
}

func (doc *Document) JsonEncode(s *jsoniter.Stream) (err error) {
	if err = s.Error; err != nil {
		return
	}

	ctx := newEncoderContext(doc.version)

	s.WriteObjectStart()

	s.WriteObjectField("openapi")
	s.WriteString(ctx.version)

	s.WriteMore()
	s.WriteObjectField("info")
	doc.info.JsonEncode(ctx, s)

	if len(doc.servers) > 0 {
		s.WriteMore()
		s.WriteObjectField("servers")
		s.WriteArrayStart()

		for i := range doc.servers {
			if i != 0 {
				s.WriteMore()
			}

			doc.servers[i].JsonEncode(ctx, s)
		}

		s.WriteArrayEnd()
	}

	s.WriteMore()
	s.WriteObjectField("paths")
	doc.paths.JsonEncode(ctx, s)

	if len(doc.webhooks) > 0 {
		s.WriteMore()
		s.WriteObjectField("webhooks")
		s.WriteObjectStart()
		var written bool
		for name, webhook := range iterate.SortedMap(doc.webhooks) {
			if written {
				s.WriteMore()
			}
			written = true
			s.WriteObjectField(name)
			encodeWebhook(webhook, ctx, s)
		}
		s.WriteObjectEnd()
	}

	doc.encodeReferences(s, ctx)

	s.WriteObjectEnd()

	return s.Error
}

func (doc *Document) AddSecurityScheme(scheme SecurityScheme) (err error) {
	for i := range doc.securitySchemes {
		if doc.securitySchemes[i].SchemeName == scheme.SchemeName {
			return fmt.Errorf("a security scheme with name '%s' does already exist", scheme.SchemeName)
		}
	}

	doc.securitySchemes = append(doc.securitySchemes, scheme)

	return
}

func (doc *Document) encodeReferences(s *jsoniter.Stream, ctx *encoderContext) {
	s.WriteMore()
	s.WriteObjectField("components")
	s.WriteObjectStart()

	/*
		"securitySchemes": {
			"token": {
				"description": "API token",
				"type": "http",
				"scheme": "bearer",
				"bearerFormat": "base32hex"
			}
		}
	*/

	if len(doc.securitySchemes) > 0 {
		s.WriteObjectField("securitySchemes")
		s.WriteObjectStart()

		for i := range doc.securitySchemes {
			if i != 0 {
				s.WriteMore()
			}

			s.WriteObjectField(doc.securitySchemes[i].SchemeName)
			doc.securitySchemes[i].JsonEncode(s)
		}

		// s.WriteObjectField("token")
		// s.WriteObjectStart()

		// s.WriteObjectField("description")
		// s.WriteString("API token")

		// s.WriteMore()
		// s.WriteObjectField("type")
		// s.WriteString("http")

		// s.WriteMore()
		// s.WriteObjectField("scheme")
		// s.WriteString("bearer")

		// s.WriteMore()
		// s.WriteObjectField("bearerFormat")
		// s.WriteString("base32hex")

		// s.WriteObjectEnd()

		s.WriteObjectEnd()

		if len(ctx.refs) > 0 {
			s.WriteMore()
		}
	}

	if len(ctx.refs) > 0 {
		s.WriteObjectField("schemas")
		s.WriteObjectStart()

		for i, ref := range ctx.allRefs() {
			if i != 0 {
				s.WriteMore()
			}

			s.WriteObjectField(ref.Name)
			encodeSchema(ctx, s, ref.Schema)
		}

		s.WriteObjectEnd()
	}

	s.WriteObjectEnd()

	if len(ctx.tags) > 0 {
		s.WriteMore()
		s.WriteObjectField("tags")
		s.WriteArrayStart()

		var written bool

		for _, tag := range iterate.SortedMap(ctx.tags) {
			if written {
				s.WriteMore()
			} else {
				written = true
			}

			tag.JsonEncode(ctx, s)
		}

		s.WriteArrayEnd()
	}
}
