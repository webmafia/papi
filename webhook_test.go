package papi

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/webmafia/papi/openapi"
	"github.com/webmafia/papi/registry"
)

type WebhookEvent struct {
	ID     string  `json:"id"`
	Amount float64 `json:"amount" flags:"nullable"`
}

func webhookTestAPI(t *testing.T, doc *openapi.Document) *API {
	t.Helper()
	api, err := NewAPI(registry.NewRegistry(), Options{OpenAPI: doc})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func TestWebhookDocument(t *testing.T) {
	doc := openapi.NewDocument(openapi.Info{Title: "Orders", Version: "1"})
	api := webhookTestAPI(t, doc)
	options := WebhookOptions{Name: "orderCreated", TokenHeader: "X-Webhook-Token"}
	if _, err := NewWebhook[WebhookEvent](api, options); err == nil {
		t.Fatal("OpenAPI 3.0 accepted a webhook")
	}
	if err := doc.SetVersion("3.1"); err != nil {
		t.Fatal(err)
	}
	// The generated scheme must not collide with a scheme already in use.
	if err := doc.AddSecurityScheme(openapi.SecurityScheme{SchemeName: "orderCreatedToken", Type: "http", Scheme: "bearer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWebhook[WebhookEvent](api, options); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWebhook[WebhookEvent](api, options); err == nil {
		t.Fatal("duplicate webhook accepted")
	}
	if _, err := NewWebhook[WebhookEvent](api, WebhookOptions{Name: "publicEvent"}); err != nil {
		t.Fatal(err)
	}
	if err := doc.SetVersion("3.0"); err == nil {
		t.Fatal("downgrade discarded webhook support")
	}
	if err := AddRoute(Advanced(api), AdvancedRoute[struct{}, struct{}]{
		OperationId: "webhook-order-created",
		Method:      "GET",
		Path:        "/collision",
		Handler:     func(*RequestCtx, *struct{}, *struct{}) error { return nil },
	}); err == nil {
		t.Fatal("route with conflicting operation ID accepted")
	}
	var buf bytes.Buffer
	if err := api.WriteOpenAPI(&buf); err != nil {
		t.Fatal(err)
	}
	var output struct {
		Version  string `json:"openapi"`
		Paths    map[string]any
		Webhooks map[string]map[string]struct {
			ID          string `json:"operationId"`
			Security    []map[string][]string
			RequestBody struct {
				Required bool
				Content  map[string]struct{ Schema map[string]any }
			}
			Responses map[string]map[string]any
		}
		Components struct {
			SecuritySchemes map[string]map[string]any
			Schemas         map[string]struct{ Properties map[string]map[string]any }
		}
	}
	if err := json.Unmarshal(buf.Bytes(), &output); err != nil {
		t.Fatal(err)
	}
	op := output.Webhooks["orderCreated"]["post"]
	if output.Version != "3.1.0" || len(output.Paths) != 0 || op.ID != "webhook-order-created" || !op.RequestBody.Required {
		t.Fatalf("invalid webhook document: %s", buf.Bytes())
	}
	if len(op.Security) != 1 || output.Components.SecuritySchemes["orderCreatedToken2"]["name"] != "X-Webhook-Token" {
		t.Fatalf("invalid security schemes: %s", buf.Bytes())
	}
	if _, exists := op.Security[0]["orderCreatedToken2"]; !exists {
		t.Fatal("webhook references the wrong security scheme")
	}
	if response := op.Responses["204"]; response["description"] != "Event accepted" || response["content"] != nil {
		t.Fatalf("invalid acknowledgment: %v", response)
	}
	if security := output.Webhooks["publicEvent"]["post"].Security; security == nil || len(security) != 0 {
		t.Fatalf("unauthenticated webhook security must be an explicit empty array: %v", security)
	}
	if !reflect.DeepEqual(output.Components.Schemas["WebhookEvent"].Properties["amount"]["type"], []any{"number", "null"}) {
		t.Fatal("webhook schema did not use OpenAPI 3.1 nullability")
	}
}

func TestWebhookDelivery(t *testing.T) {
	var calls atomic.Int32
	type request struct{ token, body string }
	requests := make(chan request, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/redirect":
			w.Header().Set("Location", "/event")
			w.WriteHeader(302)
		case "/retry":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(429)
		case "/slow":
			time.Sleep(100 * time.Millisecond)
			w.WriteHeader(204)
		default:
			if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("unexpected request: %s %v", r.Method, r.Header)
			}
			data, _ := io.ReadAll(r.Body)
			requests <- request{r.Header.Get("X-Webhook-Token"), string(data)}
			w.WriteHeader(204)
		}
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	previousTLS := webhookClient.TLSConfig
	webhookClient.TLSConfig = &tls.Config{RootCAs: roots}
	defer func() {
		webhookClient.CloseIdleConnections()
		webhookClient.TLSConfig = previousTLS
	}()
	hook, err := NewWebhook[WebhookEvent](webhookTestAPI(t, nil), WebhookOptions{Name: "event", TokenHeader: "X-Webhook-Token"})
	if err != nil {
		t.Fatal(err)
	}
	destination := WebhookDestination{URL: server.URL + "/event", Token: "secret"}
	event := WebhookEvent{ID: "evt_1", Amount: 12.5}
	if err := hook.Send(destination, &event, time.Second); err != nil {
		t.Fatal(err)
	}
	received := <-requests
	if received.token != "secret" || received.body != `{"id":"evt_1","amount":12.5}` {
		t.Fatalf("unexpected delivery: %+v", received)
	}
	raw := []byte(`{"id":"raw","amount":1}`)
	if err := hook.SendJSON(destination, raw, time.Second); err != nil {
		t.Fatal(err)
	}
	if received = <-requests; received.body != string(raw) {
		t.Fatalf("encoded payload changed: %+v", received)
	}
	raw[0] = 'x' // The borrowed buffer can be reused after SendJSON returns.
	if err := hook.Send(destination, &event, time.Second); err != nil {
		t.Fatal(err)
	}
	if received = <-requests; received.body != `{"id":"evt_1","amount":12.5}` {
		t.Fatal("pooled request retained a previously borrowed body")
	}
	before := calls.Load()
	for _, invalid := range []WebhookDestination{
		{URL: "http://example.com", Token: "secret"},
		{URL: "https://user:password@example.com", Token: "secret"},
		{URL: "https://@example.com", Token: "secret"},
		{URL: "https://:443", Token: "secret"},
		{URL: destination.URL + "#fragment", Token: "secret"},
		{URL: destination.URL},
		{URL: destination.URL, Token: "bad\r\ntoken"},
	} {
		if err := hook.Send(invalid, &event, time.Second); err == nil {
			t.Fatal("invalid destination accepted")
		}
	}
	if err := hook.Send(destination, &event, 0); err == nil {
		t.Fatal("non-positive timeout accepted")
	}
	if err := hook.Send(destination, &WebhookEvent{Amount: math.NaN()}, time.Second); err == nil {
		t.Fatal("JSON encoding error was ignored")
	}
	if calls.Load() != before {
		t.Fatal("invalid delivery made an HTTP request")
	}
	destination.URL = server.URL + "/redirect"
	var status *WebhookStatusError
	if err := hook.Send(destination, &event, time.Second); !errors.As(err, &status) || status.StatusCode != 302 {
		t.Fatalf("expected redirect error, got %v", err)
	}
	if calls.Load() != before+1 {
		t.Fatal("redirect was followed")
	}
	destination.URL = server.URL + "/retry"
	if err := hook.Send(destination, &event, time.Second); !errors.As(err, &status) || status.RetryAfter != 7*time.Second {
		t.Fatalf("expected Retry-After, got %v", err)
	}
	if calls.Load() != before+2 {
		t.Fatal("direct delivery retried")
	}
	destination.URL = server.URL + "/slow"
	if err := hook.Send(destination, &event, 10*time.Millisecond); !errors.Is(err, fasthttp.ErrTimeout) {
		t.Fatalf("expected timeout, got %v", err)
	}
	public, err := NewWebhook[WebhookEvent](webhookTestAPI(t, nil), WebhookOptions{Name: "public"})
	if err != nil {
		t.Fatal(err)
	}
	destination.URL = server.URL + "/event"
	if err := public.Send(destination, &event, time.Second); err != nil {
		t.Fatal(err)
	}
	if received = <-requests; received.token != "" {
		t.Fatal("unauthenticated webhook sent a token")
	}
}

func BenchmarkWebhookEncode(b *testing.B) {
	type payload struct {
		ID      string     `json:"id"`
		Padding [8192]byte `json:"-"`
	}
	api, err := NewAPI(registry.NewRegistry())
	if err != nil {
		b.Fatal(err)
	}
	hook, err := NewWebhook[payload](api, WebhookOptions{Name: "benchmark"})
	if err != nil {
		b.Fatal(err)
	}
	value := payload{ID: "event"}
	var buffer bytes.Buffer
	buffer.Grow(128)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buffer.Reset()
		if err := hook.Encode(&buffer, &value); err != nil {
			b.Fatal(err)
		}
	}
}

type webhookCustomJSON struct{}

func (*webhookCustomJSON) MarshalJSON() ([]byte, error) { return []byte(`"custom"`), nil }

func checkWebhookEncoding[T any](t *testing.T, payload *T, want string) {
	t.Helper()
	hook, err := NewWebhook[T](webhookTestAPI(t, nil), WebhookOptions{Name: "encoding"})
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err := hook.Encode(&buffer, payload); err != nil {
		t.Fatal(err)
	}
	if buffer.String() != want {
		t.Fatalf("encoded %T as %q, want %q", payload, buffer.String(), want)
	}
}

func TestWebhookEncodingVariants(t *testing.T) {
	number := 7
	value := struct {
		Number *int `json:"number"`
	}{Number: &number}
	checkWebhookEncoding(t, &value, `{"number":7}`)
	checkWebhookEncoding(t, &[]int{1, 2}, `[1,2]`)
	checkWebhookEncoding(t, &map[string]string{"id": "event"}, `{"id":"event"}`)
	checkWebhookEncoding(t, &webhookCustomJSON{}, `"custom"`)
	custom := &webhookCustomJSON{}
	checkWebhookEncoding(t, &custom, `"custom"`)
	checkWebhookEncoding[WebhookEvent](t, nil, `null`)
	var pointer *WebhookEvent
	checkWebhookEncoding(t, &pointer, `null`)
}
