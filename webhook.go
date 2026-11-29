package papi

import (
	"bytes"
	"encoding"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unsafe"

	jsoniter "github.com/json-iterator/go"
	"github.com/modern-go/reflect2"
	"github.com/valyala/fasthttp"
	"github.com/webmafia/fast"
	"github.com/webmafia/papi/internal"
	"github.com/webmafia/papi/internal/json"
)

var (
	ErrInvalidWebhookDestination = errors.New("invalid webhook destination: HTTPS URL without credentials or fragment required")
	ErrMissingWebhookToken       = errors.New("missing webhook token")
	webhookClient                = fasthttp.Client{MaxIdemponentCallAttempts: 1, MaxResponseBodySize: 1 << 20}
)

// WebhookOptions describes an outgoing JSON event. An empty TokenHeader disables authentication.
type WebhookOptions struct {
	Name          string
	Description   string
	SuccessStatus int // Defaults to 204.
	TokenHeader   string
}

// WebhookDestination is a subscriber's URL and optional shared credential.
type WebhookDestination struct {
	URL   string
	Token string
}

// Webhook is a typed event definition. Create definitions during startup; sending is concurrency-safe.
type Webhook[T any] struct {
	options WebhookOptions
	encoder jsoniter.ValEncoder
}

// NewWebhook prepares an encoder and, if documentation is enabled, registers an OpenAPI 3.1 webhook.
func NewWebhook[T any](api *API, options WebhookOptions) (*Webhook[T], error) {
	if api == nil || strings.TrimSpace(options.Name) == "" {
		return nil, fmt.Errorf("webhook requires an API and a name")
	}
	if options.SuccessStatus == 0 {
		options.SuccessStatus = fasthttp.StatusNoContent
	}
	if options.SuccessStatus < 200 || options.SuccessStatus > 299 {
		return nil, fmt.Errorf("webhook acknowledgment must be a 2xx status")
	}
	if options.TokenHeader != "" {
		for _, c := range options.TokenHeader {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
				return nil, fmt.Errorf("invalid webhook token header")
			}
		}
		switch strings.ToLower(options.TokenHeader) {
		case "host", "content-type", "content-length", "connection", "transfer-encoding", "trailer", "upgrade":
			return nil, fmt.Errorf("webhook token header conflicts with HTTP delivery headers")
		}
	}
	if _, exists := api.webhooks[options.Name]; exists {
		return nil, fmt.Errorf("duplicate webhook: %s", options.Name)
	}
	typ := reflect.TypeFor[T]()
	if api.opt.OpenAPI != nil {
		schema, err := api.reg.Schema(typ)
		if err != nil {
			return nil, err
		}
		_, id := internal.ParseName(options.Name)
		if err := internal.AddWebhookToDocument(api.opt.OpenAPI, internal.Webhook{
			Name: options.Name, Id: "webhook-" + id, Description: options.Description,
			RequestBody: schema, SuccessStatus: options.SuccessStatus, TokenHeader: options.TokenHeader,
		}); err != nil {
			return nil, err
		}
	}
	// jsoniter's pointer adapter allocates an intermediate pointer per call.
	// Ordinary values can be encoded directly; retain pointer semantics for
	// pointer-like types and custom pointer-receiver marshalers.
	var encoder jsoniter.ValEncoder
	valueType := reflect2.Type2(typ)
	if valueType.LikePtr() || reflect.PointerTo(typ).Implements(reflect.TypeFor[stdjson.Marshaler]()) || reflect.PointerTo(typ).Implements(reflect.TypeFor[encoding.TextMarshaler]()) {
		encoder = json.EncoderOf(typ)
	} else {
		encoder = jsoniter.ConfigFastest.EncoderOf(valueType)
	}
	webhook := &Webhook[T]{options: options, encoder: encoder}
	if api.webhooks == nil {
		api.webhooks = make(map[string]struct{})
	}
	api.webhooks[options.Name] = struct{}{}
	return webhook, nil
}

// Encode writes JSON to caller-owned storage without copying the payload.
// The writer and payload are borrowed only for this call. Reset reusable buffers before encoding.
func (webhook *Webhook[T]) Encode(dst io.Writer, payload *T) error {
	s := json.AcquireStream(dst)
	defer json.ReleaseStream(s)
	if payload == nil {
		s.WriteNil()
	} else {
		webhook.encoder.Encode(unsafe.Pointer(payload), s)
	}
	return s.Flush()
}

// Marshal encodes a value into owned JSON bytes. For reusable storage, prefer Encode.
func (webhook *Webhook[T]) Marshal(payload T) ([]byte, error) {
	var buf bytes.Buffer
	if err := webhook.Encode(&buf, &payload); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Send performs a single delivery. SendPtr avoids copying large payload values.
func (webhook *Webhook[T]) Send(destination WebhookDestination, payload T, timeout time.Duration) error {
	return webhook.SendPtr(destination, &payload, timeout)
}

// SendPtr encodes directly into a pooled request body and performs one delivery.
// The payload is borrowed until this call returns; it must not be changed concurrently.
func (webhook *Webhook[T]) SendPtr(destination WebhookDestination, payload *T, timeout time.Duration) error {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	if err := webhook.prepare(req, destination, timeout); err != nil {
		return err
	}
	if err := webhook.Encode(req.BodyWriter(), payload); err != nil {
		return err
	}
	return webhook.send(req, timeout)
}

// SendJSON borrows already encoded JSON until delivery completes, without copying it.
// Payload must be valid JSON and must not be changed concurrently.
func (webhook *Webhook[T]) SendJSON(destination WebhookDestination, payload []byte, timeout time.Duration) error {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	if err := webhook.prepare(req, destination, timeout); err != nil {
		return err
	}
	req.SetBodyRaw(payload)
	return webhook.send(req, timeout)
}

func (webhook *Webhook[T]) send(req *fasthttp.Request, timeout time.Duration) error {
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	if err := webhookClient.DoTimeout(req, resp, timeout); err != nil {
		return fmt.Errorf("webhook delivery: %w", err)
	}
	if resp.StatusCode() != webhook.options.SuccessStatus {
		return &WebhookStatusError{StatusCode: resp.StatusCode(), RetryAfter: webhookRetryAfter(string(resp.Header.Peek("Retry-After")))}
	}
	return nil
}

func (webhook *Webhook[T]) prepare(req *fasthttp.Request, destination WebhookDestination, timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("webhook timeout must be positive")
	}
	if len(destination.URL) < 8 || !strings.EqualFold(destination.URL[:8], "https://") {
		return ErrInvalidWebhookDestination
	}
	authority := destination.URL[8:]
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	if strings.ContainsRune(authority, '@') {
		return ErrInvalidWebhookDestination
	}
	// Parse and validate once, using the request's reusable URI buffers.
	uri := req.URI()
	if err := uri.Parse(nil, fast.StringToBytes(destination.URL)); err != nil || len(uri.Host()) == 0 || uri.Host()[0] == ':' || len(uri.Hash()) != 0 {
		return ErrInvalidWebhookDestination
	}
	if webhook.options.TokenHeader != "" {
		if strings.TrimSpace(destination.Token) == "" {
			return ErrMissingWebhookToken
		}
		for _, c := range destination.Token {
			if c < 32 || c == 127 {
				return fmt.Errorf("%w: invalid header value", ErrMissingWebhookToken)
			}
		}
		req.Header.Set(webhook.options.TokenHeader, destination.Token)
	}
	req.Header.SetMethod("POST")
	req.Header.SetContentType("application/json")
	return nil
}

// WebhookStatusError reports an unexpected acknowledgment without retaining credentials or body data.
type WebhookStatusError struct {
	StatusCode int
	RetryAfter time.Duration
}

func (err *WebhookStatusError) Error() string {
	return fmt.Sprintf("unexpected webhook status: %d", err.StatusCode)
}

func webhookRetryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		if seconds > int64((1<<63-1)/time.Second) {
			return time.Duration(1<<63 - 1)
		}
		return time.Duration(seconds) * time.Second
	}
	for _, layout := range []string{time.RFC1123, time.RFC850, time.ANSIC} {
		if deadline, err := time.Parse(layout, value); err == nil {
			return max(0, time.Until(deadline))
		}
	}
	return 0
}
