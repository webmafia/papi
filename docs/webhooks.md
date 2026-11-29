# Webhooks

Webhooks notify another system when an event occurs, so it does not need to poll your API. Papi sends JSON `POST` requests and generates standalone OpenAPI 3.1 webhook definitions.

There are two ways to create a webhook:

| Creation path | Use it when | Benefits |
| --- | --- | --- |
| `webhook.NewWebhook(service, sample, options)` | You want one shared delivery service backed by application-provided storage. | Persistent delivery, subscriber fan-out, workers, and automatic retries. |
| `papi.NewWebhook[T](api, options)` | You want to send to explicit destinations or already have delivery infrastructure. | A typed handle, compile-time payload checking, and direct control over when and where to send. |

Both use the same typed encoder, authentication options, and OpenAPI generation. The service wrapper calls `papi.NewWebhook` internally. Choose one creation path for each webhook name; registering the same name twice on an API returns an error.

## Common setup

These examples use `github.com/webmafia/papi`, its `openapi` and `registry` packages, and `github.com/webmafia/papi/webhook` for the shared service. The module targets Go 1.24.

Define the event payload and create an API with OpenAPI 3.1 enabled:

```go
type OrderCreated struct {
    EventID string `json:"eventId"`
    OrderID string `json:"orderId"`
}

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

The default document version remains 3.0. When `Options.OpenAPI` is set, webhook registration requires 3.1. You can also send webhooks without an OpenAPI document. Use `api.WriteOpenAPI` to write the generated JSON; see the [README](../README.md#exposing-openapi) for serving it over HTTP, with or without authentication.

## Create webhooks through the shared service

Use one service for the project and supply an application adapter implementing `webhook.Store`:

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

Register each event type on that same service:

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

The sample `OrderCreated{}` supplies the Go type; its contents are not published. The service retains the typed encoder and sender, so application components only need the shared service rather than individual webhook handles.

Register all definitions before starting the workers. Publish an event using an application context:

```go
if err := service.Start(); err != nil {
    return err
}

event := OrderCreated{EventID: "evt_123", OrderID: "order_456"}
if err := service.Publish(ctx, "orderCreated", &event); err != nil {
    return err
}
```

`Publish` encodes the event and calls `Store.Enqueue`, which resolves subscriptions and persists the deliveries. It returns after enqueueing succeeds, without waiting for HTTP delivery. The store can select subscribers and create deliveries atomically in one transaction; Papi contains no database-specific logic.

Supply the registered payload type or a pointer to it. A pointer avoids copying and boxing a large event. The payload is borrowed until `Publish` returns. Unknown names, mismatched types, encoding failures, and enqueue failures return an error. The context controls enqueueing; accepted deliveries continue independently afterward.

One dispatcher claims deliveries and distributes them to workers through a channel. Four workers can process four deliveries concurrently, including deliveries of the same event to different subscribers. The dispatcher only claims work for available worker slots, so leased deliveries do not queue behind busy workers.

The dispatcher checks storage immediately on startup. After `Publish` successfully stores an event, it wakes the dispatcher to claim and distribute ready deliveries immediately, subject to worker availability. Overlapping wakeups are combined. A failed publish does not wake it. The dispatcher drains ready work as workers become available, then waits; idle workers do not poll storage.

The recovery timer starts when draining stops because a claim returns `ErrNoDelivery` or an error. It waits one minute by default before checking again, covering persisted work, expired leases, and events stored by other processes. The timer is stopped while draining and restarts afterward, so a recovery check does not immediately follow a publish-triggered check. Retries scheduled by this service use a separate timer to wake the same dispatcher when due, without putting workers to sleep. After a restart, future retries are discovered by recovery polling once they become eligible.

### Queueing deliveries in an application transaction

Use `service.Signal()` when your application queues deliveries in the same transaction as a business change. This is a **transactional outbox**: the business change, event, and delivery records commit together, preventing committed changes from losing their notifications and rolled-back changes from producing them. Commit that transaction first, then signal the dispatcher:

```go
// Application-defined storage method: update the order, store the event,
// resolve subscribers, and queue deliveries in one transaction. Commit before returning.
if err := store.UpdateOrderAndQueueDeliveries(ctx, &order, &event); err != nil {
    return err
}
service.Signal()
```

The committed delivery records serve as the outbox, and Papi consumes them directly through `Store.Claim`; no separate outbox-forwarding process is needed. The application must store valid JSON matching a registered webhook definition and delivery records compatible with its `Store.Claim` and `Store.Finish` implementations. This bypasses `Publish` and `Store.Enqueue`; do not also publish the same event. The `Store` interface remains unchanged, and `Publish` remains available for service-managed encoding and enqueueing.

`Signal` is a nonblocking wakeup hint, safe for concurrent callers; overlapping notifications are combined. It neither stores data nor waits for claiming or delivery. The dispatcher drains ready work as workers become available. If the application crashes after committing but before signaling, startup and recovery checks still discover the deliveries. A signal only wakes this service instance; other instances discover shared work through their own checks. Signaling does not start or restart a stopped service.

### Shutdown

During application shutdown, stop the service before closing its storage:

```go
shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
defer cancel()

if err := service.Close(shutdownCtx); err != nil {
    return err
}
```

`Close` stops accepting events and requesting claims, then waits for active work. Only a successful return confirms that the service has stopped. If the context expires, workers may still be active: keep their storage open and wait again with a new context. An in-flight HTTP request finishes or reaches its delivery timeout; it cannot be canceled through the shutdown context.

## Create a webhook for direct delivery

Use this path when your application selects destinations and controls persistence and retries itself:

```go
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

The returned `*papi.Webhook[OrderCreated]` is a long-lived, concurrency-safe handle. Pass an explicit destination and payload to send one notification:

```go
destination := papi.WebhookDestination{
    URL:   "https://accounting.example/events",
    Token: token,
}
event := OrderCreated{EventID: "evt_123", OrderID: "order_456"}

if err := orderCreated.Send(destination, &event, 10*time.Second); err != nil {
    return err
}
```

`Send` checks the payload type at compile time and encodes directly into a pooled request body. It performs one synchronous attempt, returning an error for invalid configuration, encoding failure, transport failure, timeout, or a status different from `SuccessStatus`. It does not look up subscribers, enqueue work, or retry.

The payload is borrowed until the call returns. Delivery uses a reused `fasthttp.Client` with connection pooling. The timeout bounds HTTP delivery, not encoding, and must be positive. Requests do not follow redirects or perform transport-level retries. A timeout does not prove that the receiver did not process the event.

Additional helpers are available for custom integrations:

| Method | Behavior |
| --- | --- |
| `Encode(writer, &event)` | Write JSON to caller-owned storage without copying the event. Reset reusable buffers before encoding. |
| `SendJSON(destination, payload, timeout)` | Send already encoded JSON without copying it. The bytes must remain unchanged until the call returns. |

A `WebhookStatusError` exposes an unexpected status and parsed `RetryAfter`. `ErrInvalidWebhookDestination` and `ErrMissingWebhookToken` identify permanent destination/configuration errors. Receiver response bodies are limited to 1 MiB; acknowledgments should be empty.

## Definition options and authentication

The same `papi.WebhookOptions` applies to both creation paths:

| Option | Meaning |
| --- | --- |
| `Name` | Required identifier, unique per API even when documentation is disabled. |
| `Description` | Describes when the event is sent and what it contains. |
| `SuccessStatus` | Exact acknowledgment status expected from the receiver. Defaults to `204`; must be a `2xx` status. |
| `TokenHeader` | Authentication header chosen by your application, such as `X-Webhook-Token`. Omitted or empty disables token authentication. |

With `TokenHeader` configured, each destination must supply a non-empty token acceptable as an HTTP header value. Papi sends it in that header on every request. The receiver supplies its token during subscription setup and verifies it before processing notifications. Papi does not generate a replacement or include actual tokens in documentation.

If `TokenHeader` is omitted, notifications carry no authentication header and any destination token is ignored. All destinations require HTTPS URLs without embedded credentials or a non-empty fragment. Webhook URLs and tokens should be validated when subscriptions are created. Protect subscription management through the application's normal authentication and destination policy.

Subscriptions are application data. Manage them through ordinary Papi routes, a dashboard, or configuration. The route examples below use an authenticated webhook definition, so subscription requests require a token. The `writeonly` flag documents an input-only field; it does not redact logs or encrypt storage. Incoming route permissions and outgoing webhook tokens are configured independently.

The receiving system gets a notification like this and acknowledges it with `204 No Content`:

```http
POST /events
Host: accounting.example
Content-Type: application/json
X-Webhook-Token: <subscriber-supplied-token>

{"eventId":"evt_123","orderId":"order_456"}
```

## Subscribe and unsubscribe

These routes let a receiver register its URL and token for `orderCreated`, then remove the subscription by ID. The storage interface below belongs to the application; its methods are not part of `webhook.Store`. One concrete adapter can implement both interfaces.

```go
type Subscription struct {
    ID string `json:"id"`
}

type SubscriptionStore interface {
    Create(ctx context.Context, name string, destination *papi.WebhookDestination, out *Subscription) error
    Delete(ctx context.Context, name string, id string) error
}

type OrderSubscriptions struct {
    Store SubscriptionStore
}

func (routes OrderSubscriptions) SubscribeToOrders(api *papi.API) error {
    type request struct {
        Body struct {
            URL   string `json:"url" flags:"required"`
            Token string `json:"token" flags:"required,writeonly"`
        } `body:"json"`
    }

    return papi.POST(api, papi.Route[request, Subscription]{
        Path: "/subscriptions/orders",
        Handler: func(ctx *papi.RequestCtx, req *request, resp *Subscription) error {
            destination := papi.WebhookDestination{
                URL:   req.Body.URL,
                Token: req.Body.Token,
            }
            return routes.Store.Create(ctx, "orderCreated", &destination, resp)
        },
    })
}

func (routes OrderSubscriptions) UnsubscribeFromOrders(api *papi.API) error {
    type request struct {
        ID string `param:"id" flags:"required"`
    }
    type response struct {
        Deleted bool `json:"deleted"`
    }

    return papi.DELETE(api, papi.Route[request, response]{
        Path: "/subscriptions/orders/{id}",
        Handler: func(ctx *papi.RequestCtx, req *request, resp *response) error {
            if err := routes.Store.Delete(ctx, "orderCreated", req.ID); err != nil {
                return err
            }
            resp.Deleted = true
            return nil
        },
    })
}
```

This example uses `context` from the standard library. Register the group during startup, before serving requests:

```go
if err := api.RegisterRoutes(OrderSubscriptions{Store: subscriptionStore}); err != nil {
    return err
}
```

`subscriptionStore` is your application adapter. `Create` validates the destination and caller's access, persists the subscription, and fills `out.ID`. The destination pointer and its strings are borrowed for that call; if an adapter retains them in memory, it must copy the record and clone request-backed strings with `strings.Clone`. Do not retain the request context after the handler returns. Use bounded storage contexts where needed.

`Delete` verifies that the subscription belongs to the named event and authenticated caller before removing it. Apply your normal route authentication and permission tags; a gatekeeper that requires a policy field needs that field added to these request types. Subscription IDs identify records and do not replace authorization.

The receiver subscribes with:

```http
POST /subscriptions/orders
Content-Type: application/json

{"url":"https://accounting.example/events","token":"<subscriber-supplied-token>"}
```

The successful response is `200 OK` with `{"id":"sub_123"}`. An omitted or empty token fails the request's required-field validation. For an unauthenticated definition, omit the token field from the request type.

To unsubscribe, the receiver uses that ID:

```http
DELETE /subscriptions/orders/sub_123
```

The successful response is `200 OK` with `{"deleted":true}`. Your adapter decides whether repeated deletion succeeds or returns a not-found error, using the application's normal error handling.

Unsubscribing prevents future enqueue operations from selecting the subscription. The adapter decides whether to cancel deliveries already queued; an in-flight HTTP request may still complete.

## Implement the store adapter

The shared service requires one interface. Your adapter owns subscriptions, persistent payloads, scheduling, and claim ownership:

```go
type Store interface {
    Enqueue(ctx context.Context, name string, payload []byte) error
    Claim(ctx context.Context, leaseDuration time.Duration, delivery *webhook.Delivery) error
    Finish(ctx context.Context, delivery *webhook.Delivery, result *webhook.DeliveryResult) error
}
```

### Recommended stored data

The following logical records are a useful starting point. They do not require separate tables or a particular storage engine; the adapter can combine records or resolve references when claiming work.

| Record | Recommended data |
| --- | --- |
| Subscription | Subscription ID, webhook name, destination URL, optional authentication token, and the owner/tenant scope used for authorization. An active/deleted marker is useful when retaining subscription history. |
| Published event | Internal event-record ID, webhook name, immutable JSON payload, and creation time. This shared record is optional: a delivery can contain the payload directly, but referencing one record avoids storing the same JSON for every subscriber. |
| Delivery | Stable delivery ID; a payload/event reference; a subscription reference or destination snapshot; state; attempt count; next eligible time; current claim token; lease expiry; and last error. These fields support scheduling, crash recovery, and inspection. |

Creation, last-attempt, and completion timestamps are useful for operations and retention, but are not required by Papi. The adapter assigns its record IDs. Keep an application's event ID in the payload when receivers need it for deduplication; it is distinct from the internal event-record ID and each destination's delivery ID.

`State`, `NextAttempt`, and lease expiry are essential scheduling metadata even though they are not fields on the `Delivery` returned by `Claim`. They remain inside the store. The adapter must populate every returned delivery with its name, resolved destination, payload, ID, claim token, and current attempt count.

### Method state changes

| Method | Read or check | Atomic changes |
| --- | --- | --- |
| `Enqueue` | Find the eligible subscriptions for `name`. | Persist/copy the immutable payload and create one delivery per destination with state `Pending`, `Attempts = 0`, an immediately eligible schedule, and no claim token or lease. Commit all fan-out together; an empty subscriber set succeeds without creating deliveries. |
| `Claim` | Find one `Pending` delivery whose next eligible time has arrived and whose lease is absent or expired. | Increment `Attempts`, assign a new claim token, set expiry to the storage clock plus `leaseDuration`, and fill the supplied output record. The delivery remains pending while its lease marks it as owned. Commit before returning. |
| `Finish` | Match the delivery ID and current claim token, and require an unexpired lease. | Store `result.State` and `result.LastError`, schedule `result.NextAttempt` for a pending retry, and clear the claim token and lease. Preserve the payload, identity, and attempt count. Terminal results are excluded from future claims. |

`Claim` returns `webhook.ErrNoDelivery` only when no delivery is ready; actual storage errors must propagate. `Finish` returns `webhook.ErrLeaseLost` for expired or superseded ownership without changing the record. A zero `NextAttempt` means immediately eligible, as when shutdown releases an unused claim; map that to an appropriate storage value. Replace the last error with the result's value, including clearing it on success. Clear or ignore retry scheduling for terminal states.

No database transaction spans HTTP delivery. If enqueueing fails, do not commit partial fan-out. If claiming or finishing fails after a transaction may have committed, rely on the stored lease and terminal state for recovery; do not reset attempts or assume the receiver never processed the event.

### Records and ownership

The interface exchanges these records:

```go
type Delivery struct {
    ID          string
    ClaimToken  string
    Name        string
    Destination papi.WebhookDestination
    Payload     []byte
    Attempts    int
}

type DeliveryResult struct {
    State       webhook.State
    NextAttempt time.Time
    LastError   string
}
```

`ID` is assigned by the adapter and remains stable across retries. `Name` selects the registered definition, and `Payload` contains its immutable JSON. `ClaimToken` changes for every claim; it is separate from the receiver's authentication token. `Attempts` includes the current claim, including claims followed by a crash before HTTP delivery.

| Result state | Storage action |
| --- | --- |
| `webhook.Complete` | Record success and exclude the delivery from future claims. |
| `webhook.Pending` | Release the claim and make it eligible at `NextAttempt`. |
| `webhook.Failed` | Record permanent/exhausted failure and exclude it from future claims. |

Keep terminal outcomes for inspection according to your retention policy. Subscription membership is selected at enqueue time; the adapter decides whether to snapshot credentials or load updated credentials at claim time.

Store methods must be concurrency-safe and honor contexts. Input pointers and slices are borrowed only for the call: consume or copy their contents before returning. Fill claim output using the supplied record's reusable payload capacity where possible, and keep that record and its bytes valid until that same output record is passed to `Claim` again. Other claims must not overwrite its storage. The dispatcher reuses a record only after its worker finishes processing it.

Use the lease duration passed to `Claim`. It is three operation timeouts plus one second, allowing for the claim call, HTTP attempt, and finish call; the default is 31 seconds. Enforce expiry using the storage clock. A process pause, crash, or failed completion update can cause redelivery after expiry, so receivers must deduplicate using a stable event ID. That event ID belongs in the application payload; a delivery ID identifies one destination's queued notification.

## Service options and retry behavior

| Option | Default | Meaning |
| --- | --- | --- |
| `Store` | Required | Application-provided adapter implementing the three-method contract. |
| `Workers` | `1` | Maximum concurrent deliveries. |
| `Timeout` | `10s` | Bounds each claim call, HTTP attempt, and finish call independently. Enqueueing uses the publisher's context. |
| `MaxAttempts` | `5` | Attempt budget, tracked persistently by claims. |
| `RetryDelay` | `1s` | Initial exponential backoff, with jitter and a 24-hour cap. |
| `PollInterval` | `1m` | Recovery delay after draining stops. Startup, successful publishes, and locally scheduled retries wake the dispatcher without waiting for this delay. |
| `OnError` | None | Optional concurrent observer for worker/storage errors; return promptly. Inspect stored results for terminal HTTP failures. |

Network failures, timeouts, HTTP `429`, and HTTP `5xx` retry while attempts remain. A longer `Retry-After` takes precedence over the computed delay. Invalid destinations, missing tokens, other unexpected statuses, and unknown webhook definitions become permanent failures. A recovered claim already beyond the attempt limit is finished as failed without another HTTP request.

A failed claim or completion update may leave ownership active until expiry, after which recovery polling can reclaim it. The service finishes acquired work using a bounded context independent of shutdown cancellation. A claim acquired during shutdown is released as pending without starting a new HTTP request.

## OpenAPI output

Both creation paths register the same standalone definition under the document's top-level `webhooks` object. Names are event identifiers, not local route paths or receiver URLs. Subscription routes, if present, are documented separately under `paths`.

The schema comes from Papi's type registry and struct tags. Webhook operation IDs are checked against other webhook and route IDs. Token authentication is an `apiKey` security scheme whose header name matches `TokenHeader`; generated scheme names avoid collisions. Unauthenticated definitions emit `"security": []` explicitly.

The standalone `orderCreated` definition is shown below. Ordinary routes and their unrelated schemas are omitted; the event fields have no `required` schema flag because none was supplied in their struct tags:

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
