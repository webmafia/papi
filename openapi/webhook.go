package openapi

import (
	"strconv"

	jsoniter "github.com/json-iterator/go"
	"github.com/webmafia/papi/internal/oas"
)

func encodeWebhook(webhook oas.Webhook[Schema], ctx *encoderContext, s *jsoniter.Stream) {
	s.WriteObjectStart()
	s.WriteObjectField("post")
	s.WriteObjectStart()
	s.WriteObjectField("operationId")
	s.WriteString(webhook.Id)
	if webhook.Description != "" {
		s.WriteMore()
		s.WriteObjectField("description")
		s.WriteString(webhook.Description)
	}
	s.WriteMore()
	s.WriteObjectField("security")
	s.WriteArrayStart()
	if webhook.Security != "" {
		s.WriteObjectStart()
		s.WriteObjectField(webhook.Security)
		s.WriteEmptyArray()
		s.WriteObjectEnd()
	}
	s.WriteArrayEnd()
	s.WriteMore()
	s.WriteObjectField("requestBody")
	s.WriteObjectStart()
	s.WriteObjectField("required")
	s.WriteTrue()
	s.WriteMore()
	s.WriteObjectField("content")
	s.WriteObjectStart()
	s.WriteObjectField("application/json")
	s.WriteObjectStart()
	s.WriteObjectField("schema")
	if err := encodeSchema(ctx, s, webhook.RequestBody); err != nil {
		s.Error = err
	}
	s.WriteObjectEnd()
	s.WriteObjectEnd()
	s.WriteObjectEnd()
	s.WriteMore()
	s.WriteObjectField("responses")
	s.WriteObjectStart()
	s.WriteObjectField(strconv.Itoa(webhook.SuccessStatus))
	s.WriteObjectStart()
	s.WriteObjectField("description")
	s.WriteString("Event accepted")
	s.WriteObjectEnd()
	s.WriteObjectEnd()
	s.WriteObjectEnd()
	s.WriteObjectEnd()
}
