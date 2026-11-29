# Webhooks

Webhooks send HTTP notifications to another system when something happens in your application. The receiving system subscribes once and receives events instead of polling your API.

Papi provides typed webhook payloads, JSON delivery, optional authentication through a configurable token header, and automatic OpenAPI 3.1 documentation. Set `TokenHeader` to enable token authentication; omitting it leaves the webhook unauthenticated. Your application owns subscriptions and decides when to send each event.

## Define a webhook

Define the JSON payload and register the webhook during API initialization:

```go
doc := openapi.NewDocument(openapi.Info{
    Title:   "Orders API",
    Version: "1.0.0",
})
if err := doc.SetVersion("3.1"); err != nil {
    return err
}

api, err := papi.NewAPI(registry.NewRegistry(), papi.Options{
    OpenAPI: doc,
})
if err != nil {
    return err
}
```

This setup uses `github.com/webmafia/papi/openapi` and `github.com/webmafia/papi/registry`. The default OpenAPI version remains 3.0; webhook registration requires an explicit 3.1 selection when documentation is enabled. Sending without an OpenAPI document is also supported.

```go
type OrderCreated struct {
    EventID string `json:"eventId"`
    OrderID string `json:"orderId"`
}

orderCreated, err := papi.NewWebhook[OrderCreated](api, papi.WebhookOptions{
    Name:          "orderCreated",
    Description:   "Sent whenever an order is created.",
    SuccessStatus: 204,
    TokenHeader:   "X-Webhook-Token",
})
if err != nil {
    return err
}
```

`NewWebhook` returns a `*papi.Webhook[OrderCreated]`. Keep this handle in the service that publishes order events. The webhook is documented as soon as it is registered, independently of subscription routes.

| Option | Meaning |
| --- | --- |
| `Name` | Webhook identifier, unique within the OpenAPI document. |
| `Description` | Describes when the notification is sent and what it contains. |
| `SuccessStatus` | HTTP status the receiver must return to acknowledge delivery. Defaults to `204` and must be a `2xx` status. |
| `TokenHeader` | Authentication header chosen by your application, such as `X-Webhook-Token`. Omitted or empty disables token authentication. |

Webhooks send `POST` requests with `Content-Type: application/json` using a reused `fasthttp.Client` with connection pooling. The payload schema is generated from the Go type using Papi's schema registry, including JSON field names, descriptions, and schema constraints.

Register webhook definitions and routes before starting the API server. Provide `Options.OpenAPI` when creating the API to enable document generation. Use `WriteOpenAPI` to write the JSON document, or also set `Options.ExposeOpenAPI` to expose it at `/openapi.json`.

The examples use `github.com/webmafia/papi` as `papi`. They target the module's Go 1.24 baseline. Generic constructors are package-level functions; methods such as `Send` and `Publish` do not introduce type parameters.

## Register subscriptions

For an authenticated webhook, a subscription stores a destination URL and a token shared with the receiver:

```go
destination := papi.WebhookDestination{
    URL:   "https://accounting.example/events",
    Token: token,
}
```

Subscriptions are ordinary application routes. They do not need a webhook binding:

```go
type SubscriptionStore interface {
    Create(ctx context.Context, webhookName string, destination papi.WebhookDestination) (string, error)
}

type OrderSubscriptions struct {
    Store SubscriptionStore
}

func (r OrderSubscriptions) Subscribe(api *papi.API) error {
    type request struct {
        Body struct {
            URL   string `json:"url" flags:"required"`
            Token string `json:"token" flags:"required,writeonly"`
        } `body:"json"`
    }

    type response struct {
        ID string `json:"id"`
    }

    return papi.POST(api, papi.Route[request, response]{
        Path: "/subscriptions/orders",

        Handler: func(ctx *papi.RequestCtx, req *request, resp *response) error {
            // Copy request-backed strings before retaining them in storage.
            destination := papi.WebhookDestination{
                URL:   strings.Clone(req.Body.URL),
                Token: strings.Clone(req.Body.Token),
            }

            id, err := r.Store.Create(ctx, "orderCreated", destination)
            if err != nil {
                return err
            }

            resp.ID = id
            return nil
        },
    })
}
```

This example uses `context` and `strings` from the Go standard library. `SubscriptionStore` is an application interface; implement it using your preferred storage.

The token is required because this example configures `TokenHeader`. Papi's request validation rejects a missing or empty token before calling the handler. For an unauthenticated webhook, omit that token field from the request type.

The request context is a `*fasthttp.RequestCtx`, as in other Papi routes. It implements `context.Context`, so it can be passed to storage, but it does not provide request-disconnect cancellation or a request deadline. Storage operations that require a deadline should use a separately bounded context, and must not retain the request context after the handler returns.

Register the subscription route group:

```go
err = api.RegisterRoutes(OrderSubscriptions{
    Store: subscriptions,
})
```

The receiving system subscribes by calling your API:

```http
POST /subscriptions/orders
Content-Type: application/json

{
  "url": "https://accounting.example/events",
  "token": "<random-shared-token>"
}
```

The webhook definition describes the event sent to receivers. This route describes how this application accepts subscriptions. OpenAPI documents them independently: the route appears under `paths`, and the event appears under `webhooks`.

Webhook registration is independent of the subscription request's fields. The URL field can have any Go name or JSON name. Your handler reads it and persists a `WebhookDestination`; delivery uses the stored URL and token explicitly.

This example associates `/subscriptions/orders` with `orderCreated` through application logic. A dashboard, configuration file, or general subscription endpoint can populate the same destination store. The standalone webhook definition does not prescribe how subscriptions are created.

Protect subscription routes with your application's normal authentication and authorization. When accepting destination URLs from consumers, apply your application's destination policy before storing them.

When using a gatekeeper that requires permission tags, add a policy field to the request struct using the permission and policy type expected by your gatekeeper, as with other Papi routes.

## Send an event

After an order has been committed, load its subscribers and send the event to each destination:

```go
event := OrderCreated{
    EventID: eventID,
    OrderID: order.ID,
}

err := orderCreated.SendPtr(destination, &event, 10*time.Second)
if err != nil {
    return err
}
```

This example uses `time` from the standard library. `eventID` is an application-generated identifier for the event, and `destination` is loaded from subscription storage. The final argument is a positive `time.Duration` that bounds the HTTP delivery attempt.

The receiving system gets:

```http
POST /events
Host: accounting.example
Content-Type: application/json
X-Webhook-Token: <random-shared-token>

{
  "eventId": "evt_123",
  "orderId": "order_456"
}
```

The receiver checks the token, accepts the event, and returns `204 No Content`, matching `SuccessStatus`.

`SendPtr` performs one synchronous delivery attempt and encodes directly into a pooled request body. The payload is borrowed until the call returns; do not modify it concurrently. `Send(destination, event, timeout)` remains available as a convenience wrapper that copies the event value. It returns an error if the timeout is non-positive, authentication configuration is invalid, encoding fails, the request fails, the delivery times out, or the receiver returns a status other than `SuccessStatus`. It does not retry or create background work. The underlying client's `MaxIdemponentCallAttempts` is set to `1` so transport-level retries do not multiply application-level attempts.

Delivery uses `fasthttp.Client.DoTimeout`. The timeout applies to the HTTP request, not payload encoding or subscription storage. `SendPtr` and `Send` do not accept a `context.Context` and do not support cancellation of an in-flight request. Once started, the call waits until delivery completes, fails, or times out. A timeout does not prove that the receiver did not process the event.

For reusable encoding storage, use `Encode(writer, &event)`: it writes JSON to the supplied writer without copying the event value. Reset a reused buffer before each call. `Marshal(event)` remains available when owned JSON bytes are needed, but allocates and copies its value argument. `SendJSON(destination, payload, timeout)` borrows already encoded bytes without copying or serializing them again; do not modify those bytes until it returns. `SendJSON` expects valid JSON produced by your encoder or loaded from trusted queue storage. The shared service uses these methods to preserve payload bytes across retries. A receiver's response body is limited to 1 MiB; acknowledgments should have no body.

For delivery across restarts, persist events in a queue or outbox and call `SendJSON` from a worker. Keep the same event ID when retrying so the receiver can recognize duplicate deliveries. Use worker-owned data and a bounded delivery timeout; request-backed values must not outlive their handler. Workers can stop scheduling new deliveries during shutdown, but must allow in-flight calls to finish or time out.

## Authentication

Your application chooses the header name through `WebhookOptions.TokenHeader`; the receiving service supplies its token when subscribing. The header name is fixed for a webhook definition and shared by all its subscriptions. It is not a field in the subscription request or `WebhookDestination`.

When `TokenHeader` is configured, each destination has its own shared token. Papi sends it in the configured header on every delivery. The receiver compares that value with its configured token before processing the event. The examples above use `X-Webhook-Token`.

To send unauthenticated webhooks, omit `TokenHeader`:

```go
orderCreated, err := papi.NewWebhook[OrderCreated](api, papi.WebhookOptions{
    Name:          "orderCreated",
    Description:   "Sent whenever an order is created.",
    SuccessStatus: 204,
})
```

This webhook sends no authentication header. Leave `WebhookDestination.Token` empty and omit the token field from your subscription request. Papi ignores any destination token when `TokenHeader` is empty. Token authentication is enabled only by explicitly configuring a header name.

Generate an unpredictable token, for example with Go's `crypto/rand` package:

```go
token := rand.Text()
```

`rand.Text` is available in Go 1.24 and returns a string directly, without an error result.

The receiver generates the token and supplies it when subscribing, as above. Papi uses the supplied token; it does not generate or return a replacement. Your application stores the token with the subscription and manages updates when the receiver rotates it. Tokens are not included in generated webhook documentation.

Delivery requires HTTPS. When `TokenHeader` is configured, delivery also requires a non-empty destination token. Papi does not follow redirects, so a destination cannot redirect the payload and token to another URL. Store tokens as credentials and exclude them from logs and subscription responses. The `writeonly` flag documents the input-only token field; it does not encrypt or redact stored values.

Webhook authentication is independent of Papi's gatekeeper. The gatekeeper protects incoming API requests; the webhook token authenticates outgoing notifications to the receiving system.

## OpenAPI documentation

Papi generates OpenAPI 3.1 documentation as JSON, with event definitions under the top-level `webhooks` object. Each definition describes the HTTP method, payload schema, authentication header, and expected acknowledgment. Its key is an event name, not a destination URL or local route path.

Webhook operations have document-wide unique operation IDs, distinct from ordinary route operation IDs. Schemas follow OpenAPI 3.1: nullable values use a type union containing `"null"`, rather than the OpenAPI 3.0 `nullable` keyword. Existing `flags:"nullable"` tags keep their meaning when generating the document.

The webhook from this example produces the following document structure. Ordinary routes, including the subscription endpoint, are omitted from `paths` here:

```json
{
  "openapi": "3.1.0",
  "info": {
    "title": "Orders API",
    "version": "1.0.0"
  },
  "paths": {},
  "webhooks": {
    "orderCreated": {
      "post": {
        "operationId": "webhook-order-created",
        "description": "Sent whenever an order is created.",
        "security": [
          {
            "orderCreatedToken": []
          }
        ],
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": {
                "$ref": "#/components/schemas/OrderCreated"
              }
            }
          }
        },
        "responses": {
          "204": {
            "description": "Event accepted"
          }
        }
      }
    }
  },
  "components": {
    "securitySchemes": {
      "orderCreatedToken": {
        "type": "apiKey",
        "in": "header",
        "name": "X-Webhook-Token",
        "description": "Shared token configured for this subscription."
      }
    },
    "schemas": {
      "OrderCreated": {
        "type": "object",
        "properties": {
          "eventId": {
            "type": "string"
          },
          "orderId": {
            "type": "string"
          }
        }
      }
    }
  }
}
```

The `apiKey` scheme describes the custom authentication header. Its `name` matches `WebhookOptions.TokenHeader`. The empty array in `"orderCreatedToken": []` means that no OAuth scopes apply. The actual token is supplied through `WebhookDestination.Token` when sending. Generated scheme identifiers are unique within the document, so webhook definitions with different token headers do not overwrite each other or the incoming API's security schemes.

When `TokenHeader` is omitted or empty, Papi generates no token security scheme for that webhook and emits `"security": []` on its operation to explicitly declare that authentication is not required, including when the document defines global security requirements.

The webhook describes the receiver's endpoint: its request body is the event Papi sends, and its response is the acknowledgment Papi expects. It does not register an incoming route on your API server.

The documented `204` response has no response body or `content` entry. The fields in `OrderCreated` are emitted by the Go encoder, but are not marked as schema-required in this example because their struct tags do not include `flags:"required"`.

## Shared webhook service

Use one webhook service for the application. The service handles typed event registration, encoding, a shared worker pool, HTTP delivery, and retry policy. Your application supplies one `Store` implementation that owns subscriptions and persistent deliveries. Papi contains no SQL or database-specific logic.

### Create the service

```go
service, err := webhook.NewService(api, webhook.ServiceOptions{
    Store:       store,
    Workers:     4,
    Timeout:     10 * time.Second,
    MaxAttempts: 5,
    RetryDelay:  time.Second,
})
if err != nil {
    return err
}
```

Import `github.com/webmafia/papi/webhook` as `webhook`. The adapter implements three methods:

```go
type Store interface {
    Enqueue(ctx context.Context, name string, payload []byte) error
    Claim(ctx context.Context, leaseDuration time.Duration, delivery *webhook.Delivery) error
    Finish(ctx context.Context, delivery *webhook.Delivery, result *webhook.DeliveryResult) error
}
```

The same adapter can implement the application-specific `SubscriptionStore.Create` method shown earlier to register subscriber URLs and tokens. Subscription management is not part of Papi's storage interface.

### Enqueue an event

`Enqueue` resolves subscriptions for the named event and atomically creates one queued delivery per destination. It must persist or copy the encoded payload before returning: the service reuses its encoding buffer immediately afterward. If no subscribers exist, enqueueing succeeds without creating deliveries.

For example, an adapter using one database can select subscribers and insert all deliveries in one transaction. It can store the immutable payload once and reference it from multiple deliveries. Papi does not prescribe a schema or storage engine and does not provide a built-in adapter.

Subscription membership is selected at enqueue time. The adapter determines whether queued deliveries retain destination credentials or load updated credentials when claimed. Retries must preserve each delivery's ID and payload.

### Claim one delivery

`Claim` atomically selects one ready delivery whose previous lease is absent or expired. It assigns a new claim token, increments the persistent attempt count, and fills the caller's reusable record:

```go
type Delivery struct {
    ID          string
    ClaimToken  string
    Name        string
    Destination papi.WebhookDestination
    Payload     []byte
    Attempts    int
}
```

`ID` identifies this destination's delivery and stays unchanged across retries. `Name` selects the webhook definition. `Payload` is already encoded JSON. `Attempts` includes the current claim, including claims followed by a worker crash before HTTP delivery. The adapter assigns delivery IDs; they are separate from your payload's event ID.

`ClaimToken` protects storage ownership. It is different from `Destination.Token`, which authenticates HTTP notifications to the receiver. Every claim, including a retry after lease expiry, must receive a new claim token.

Return `webhook.ErrNoDelivery` when no delivery is ready. Reuse `delivery.Payload` capacity where possible. The output record and payload belong to the worker and must remain valid until its next claim; the adapter must not retain or overwrite them asynchronously.

Each worker claims one delivery at a time. With four workers, up to four deliveries can be in progress, including deliveries of the same event to different destinations. Claim transactions must finish before returning; no database transaction should remain open during HTTP delivery.

### Finish a claim

After an attempt, Papi calls `Finish` with the claimed record and its outcome:

```go
type DeliveryResult struct {
    State       webhook.State
    NextAttempt time.Time
    LastError   string
}
```

| State | Storage action |
| --- | --- |
| `webhook.Complete` | Record successful acknowledgment; exclude the delivery from further claims. |
| `webhook.Pending` | Schedule a retry at `NextAttempt` and release the claim. |
| `webhook.Failed` | Record a permanent or exhausted failure; exclude the delivery from further claims. |

`Finish` must atomically verify the claim token and unexpired lease before persisting the result and releasing ownership. Update the outcome and schedule, not the stored payload or claim counter. Return `webhook.ErrLeaseLost` if ownership has expired or changed. A previous worker must never overwrite a newer claim's progress.

Pointers passed into store methods are borrowed only for the duration of the call. Consume or copy their contents before returning. All methods must honor contexts and support concurrent workers and processes. Retain terminal outcomes for inspection according to your application's retention policy.

The runtime needs no destination-list interface, batch claims, full-event snapshots, intermediate checkpoints, or lease-renewal calls. One attempt consists of `Claim`, one HTTP request, and `Finish`.

### Register webhook definitions

Create webhooks through the service wrapper during application initialization. Use this registration instead of the direct `papi.NewWebhook` call above for the same event:

```go
err = webhook.NewWebhook(service, OrderCreated{}, papi.WebhookOptions{
    Name:          "orderCreated",
    Description:   "Sent whenever an order is created.",
    SuccessStatus: 204,
    TokenHeader:   "X-Webhook-Token",
})
if err != nil {
    return err
}
```

The sample supplies the Go payload type for inference; its value is not published. The wrapper calls `papi.NewWebhook` and retains the typed encoder and sender in the shared service. Application code does not need to keep an `orderCreated` handle.

Use the same service for every event type. Names must be unique within the service. Register the same definitions at every startup before starting workers so persisted deliveries can be processed after a restart. Definitions and encoders remain in Go; subscriptions and queued deliveries belong to the store.

Registration adds the standalone webhook to the OpenAPI document. Subscription routes need no documentation binding or reference to the service.

### Publish events

Inject the shared service into application services that publish events:

```go
event := OrderCreated{
    EventID: eventID,
    OrderID: order.ID,
}
err := service.Publish(ctx, "orderCreated", &event)
```

`Publish` checks the webhook name and payload type, encodes the event, and calls `Store.Enqueue`. It returns after that operation succeeds, without waiting for HTTP delivery. Unknown names, mismatched types, encoding failures, and storage failures return an error. Supply the registered type or a pointer to it; prefer a pointer to avoid copying and boxing a large event value.

The payload is borrowed until `Publish` returns. The context controls enqueueing; canceling it after acceptance does not cancel queued deliveries. The store must persist the bytes before returning, without retaining the publisher's pooled buffer or request-backed data. Publishing by name checks the payload type at runtime; direct typed webhook handles retain compile-time checking.

### Run workers and retries

Start after registering webhook definitions and subscription routes:

```go
if err := service.Start(); err != nil {
    return err
}
```

Each worker reuses its delivery record, payload buffer, result record, and idle polling timer. It claims one delivery, sends its stored JSON using `fasthttp`, and finishes that claim before requesting another.

Service defaults are one worker, a 10-second timeout, five attempts, a one-second initial retry delay, and a 100-millisecond idle/error poll interval. `Timeout` bounds each claim call, HTTP attempt, and finish call. `PollInterval` controls how frequently idle workers check storage. An optional `OnError func(error)` observes storage/worker errors; it must be concurrency-safe and return promptly. Inspect stored outcomes for terminal HTTP delivery failures.

The service requests a lease lasting three operation timeouts plus one second, covering the claim call, HTTP attempt, and finish call without renewal. With the default timeout, that is 31 seconds. Implementations must enforce expiry using their storage clock. Long process pauses or a failure to persist a successful acknowledgment can still cause redelivery after expiry; receivers must recognize duplicate event IDs.

`MaxAttempts` includes the current claim. Network failures, timeouts, HTTP `429`, and HTTP `5xx` responses retry with increasing delays and jitter while attempts remain. Backoff is capped at 24 hours; a longer `Retry-After` takes precedence. Invalid destinations, missing required tokens, other unexpected statuses, and exhausted attempts become permanent failures. A persistent claim counter prevents crashes from resetting the retry limit. If recovery claims a delivery whose counter already exceeds the limit, the service finishes it as failed without another HTTP request.

Store errors leave the lease to expire so another worker can recover the delivery. Registered definitions must be present at startup; a delivery referencing an unknown definition is finished as failed. No database transaction spans an HTTP attempt.

Stop during application shutdown:

```go
err := service.Close(shutdownCtx)
```

`Close` stops accepting events and requesting new claims, then waits for active work up to the shutdown deadline. Already acquired claims are finished using an independent, bounded storage context. If shutdown races with a claim, the service releases it as pending without starting HTTP delivery. Pending work remains in storage for the next service instance.

The shutdown context bounds the caller's wait and cannot cancel an in-flight `fasthttp` request. Those requests finish or reach their delivery timeout. The application owns the store's lifecycle and can close its database after the service has stopped.

Direct `orderCreated.SendPtr(destination, &event, timeout)` remains available for applications that manage delivery themselves.
