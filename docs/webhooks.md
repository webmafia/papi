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

Use one webhook service for the entire application to manage delivery for all webhook types. The service wraps webhook creation and owns a shared persistent queue, destination lookup, worker pool, and retry policy. Registering a webhook adds a definition to the existing service; it does not create another service or worker pool.

### Create the service

Provide implementations of the persistent queue and destination lookup interfaces:

```go
service, err := webhook.NewService(api, webhook.ServiceOptions{
    Queue:        queue,
    Destinations: subscriptions,
    Workers:      4,
    Timeout:      10 * time.Second,
    MaxAttempts:  5,
    RetryDelay:   time.Second,
})
if err != nil {
    return err
}
```

Import `github.com/webmafia/papi/webhook` as `webhook` for the delivery service. `queue` implements its `Queue` interface using your application's persistent storage. `subscriptions` implements its `Destinations` interface:

```go
type Destinations interface {
    List(ctx context.Context, webhookName string) iter.Seq2[*papi.WebhookDestination, error]
}
```

Import `iter` from the standard library. The lookup yields the URL and token for each subscriber to the named webhook. It can read a database cursor directly without constructing an intermediate slice. A yielded pointer can refer to one reused record; the service copies that record before advancing. Strings in the record must remain immutable. Yield `(nil, err)` for lookup or iteration errors, and stop if `yield` returns false. Keep the context and cursor valid throughout iteration and close the cursor when iteration ends, including early termination. The service does not own the subscription database. A store used by both examples implements `SubscriptionStore.Create` to write subscriptions and `Destinations.List` to read them by webhook name.

The persistent queue adapter implements these methods using the exported `webhook.Job` and `webhook.Lease` types:

```go
type Queue interface {
    Enqueue(context.Context, *webhook.Job) error
    Claim(context.Context, time.Duration, *webhook.Job, *webhook.Lease) error
    Save(context.Context, webhook.Lease, *webhook.Job) error
    SaveDelivery(context.Context, webhook.Lease, int, *webhook.Delivery) error
    Renew(context.Context, webhook.Lease, time.Duration) error
    Release(context.Context, webhook.Lease, *webhook.Job) error
}
```

`Claim` atomically selects a pending job whose `NextAttempt` has arrived and whose previous lease is absent or expired. Its duration argument is the lease lifetime; return `webhook.ErrNoJob` when nothing is ready. Each claim receives a new lease token. `Claim` fills the caller-provided job and lease, reusing payload and delivery slice capacity where possible. `Save` persists the resolved snapshot while retaining the lease. `SaveDelivery` updates only the indexed destination's progress, without rewriting the payload or full snapshot. `Renew` extends the lease, and `Release` atomically saves final job progress and releases the lease. All lease-dependent updates must reject expired or superseded tokens with `webhook.ErrLeaseLost`. Do not delete completed or failed jobs; retain them for inspection and exclude them from future claims.

Queue methods must honor contexts and support concurrent processes. Input pointers and slices are borrowed only for the duration of a call; persist or copy their contents before returning. Publishing uses pooled buffers, and workers reuse claim records, payload buffers, and destination snapshots. Do not retain these records in an adapter. Incremental delivery updates keep checkpoint storage work proportional to the number of destinations. Papi provides the delivery runtime, not a database-specific queue implementation. `Job` contains the event name, owned payload bytes, lookup attempts, destination progress, scheduling time, and state (`Pending`, `Complete`, or `Failed`). Its ID is generated at publish time and is separate from your payload's event ID.

Service defaults are one worker, a 10-second timeout, five attempts, a one-second initial retry delay, a one-minute lease, and a 100-millisecond idle poll interval. `Timeout` also bounds queue and destination-lookup operations. Optional `LeaseDuration` and `PollInterval` override those defaults; leases must last at least three milliseconds. An optional `OnError func(error)` observes worker/storage errors and must be safe for concurrent calls and return promptly. Inspect retained jobs for terminal delivery failures.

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

The payload value supplies the Go type; its contents are not sent. The package-level generic wrapper infers that type, calls `papi.NewWebhook` internally, and retains the resulting webhook in the shared service. Application code does not need to keep an `orderCreated` handle. This uses ordinary generic function type inference supported by Go 1.24, not generic methods.

Repeat this call for each event type, always passing the same service. Webhook names must be unique within the service. Register the same definitions at every startup so queued events can be delivered after a restart. Registration prepares payload encoders and schemas before workers start.

The wrapper adds the webhook to the OpenAPI document at registration. Subscription routes require no documentation binding or reference to the service. Application code stores each subscription against its webhook name so the destination lookup can return the appropriate receivers.

### Publish events

Inject the shared service into application services that publish events:

```go
event := OrderCreated{
    EventID: eventID,
    OrderID: order.ID,
}
err := service.Publish(ctx, "orderCreated", &event)
```

`Publish` checks the webhook name and payload type, serializes the event, and persists it in the queue. Supply the registered payload type or a pointer to it. Prefer `*OrderCreated` in this example to avoid copying and boxing a large event value. The payload is borrowed only until `Publish` returns. It returns after persistence succeeds, without waiting for HTTP delivery. Unknown names, mismatched payload types, encoding failures, and queue failures return an error.

The context controls queue persistence. Once an event has been accepted, delivery is independent of that context. The queue persists the encoded bytes before `Publish` returns; it must not retain the publisher's pooled buffer or references to request data. Publishing by name is checked at runtime; it does not provide the compile-time payload checking of a typed webhook handle.

### Run workers and retries

Start the service after registering all webhook definitions and subscription routes. Each worker reuses its claim buffers, polling timer, and lease-renewal goroutine and ticker across jobs:

```go
if err := service.Start(); err != nil {
    return err
}
```

Workers claim queued events and look up destinations. For each event, the service persists the resolved destination list before sending and iterates over it one destination at a time. Different events can be processed concurrently by the shared worker pool. Changes to subscriptions affect events whose destinations have not yet been resolved.

Each HTTP attempt uses the registered webhook and `fasthttp` with the configured timeout. Successful destinations are recorded individually. Failed destinations are scheduled for retry without holding a worker asleep or preventing attempts to the other destinations. Retries reuse the stored payload and destination list.

`MaxAttempts` includes the initial attempt. Network failures, timeouts, HTTP `429`, and HTTP `5xx` responses are retried with increasing delays and jitter, honoring `Retry-After` when supplied. Invalid destinations, missing required tokens, and other unexpected HTTP statuses are recorded as permanent failures. Exhausted deliveries are retained as failed jobs for inspection.

Exponential backoff is capped at 24 hours; a longer `Retry-After` still takes precedence. An attempt is checkpointed before starting HTTP delivery so a process crash cannot reset the attempt counter. Destination lookup failures have their own attempt counter, bounded by the same `MaxAttempts`.

The persistent queue interface supports atomic claims with expiring leases, recording the destination snapshot and per-destination progress, delayed retries, acknowledgment, and terminal failures. A process crash releases work through lease expiry. A crash after the receiver accepts an event but before progress is saved can result in another delivery, so receivers must recognize duplicate event IDs.

Destination lookup errors are retried without replacing them with an empty subscriber list. An empty successful lookup completes the event without HTTP delivery. Workers renew active leases, and queue updates are checked against the current lease owner so an expired claim cannot overwrite newer progress. Saved destination snapshots include tokens and must be protected as credentials. Token or URL changes affect snapshots resolved afterward; retries of existing snapshots use their saved credentials and destinations.

Stop the service during application shutdown:

```go
err := service.Close(shutdownCtx)
```

`Close` stops accepting new events and claiming new jobs, then waits for active attempts up to the shutdown deadline. Pending deliveries remain in persistent storage. The shutdown context bounds how long the caller waits; it cannot cancel an in-flight `fasthttp` request. Those requests finish or reach their delivery timeout.

The shared service handles delivery orchestration. Direct `orderCreated.SendPtr(destination, &event, timeout)` remains available for applications that manage their own delivery loop.
