# Sending usage events

Usage reaches OpenRails as events, in the shape Stripe meters, OpenMeter, Lago and Orb take: an id, a customer, an event type, a time and properties. Meters aggregate them (`sum` or `count`) and metered prices price the meters ([the Go client](client.md#usage-and-running-charges)). A [gate](client.md#allowances-and-the-gate) sends one event per captured request for you; send the rest in batches.

```http
POST /v1/usage/events
Authorization: Bearer <application credential with merchant:usage:manage>

{"events": [{
  "id": "req_7f3a",
  "source": "api-gateway",
  "customer_id": "0190d1c2-5b7e-7c1a-9f00-2b6f3e1d4a77",
  "event_type": "chat",
  "timestamp": "2026-12-04T10:00:00Z",
  "properties": {"tokens": 1200, "model": "gpt-x"}
}]}
```

In Go, `Usage().Create`:

```go guide:usage-events
events := make([]billing.UsageEvent, 0, len(calls))
for _, c := range calls {
	events = append(events, billing.UsageEvent{
		ID:          c.ID,          // with Source, the identity: sent again, it counts once
		Source:      "api-gateway", // optional
		CustomerKey: customerKey,   // your own key for the customer, or CustomerID
		EventType:   "chat",        // the meters' event_type
		Timestamp:   c.At,          // optional: receipt when zero
		Properties:  billing.UsageProperties{"tokens": c.Tokens, "model": c.Model},
	})
}
res, err := shop.Usage().Create(ctx, billing.CreateUsageEventsParams{Events: events})
if err != nil {
	return err // nothing was stored: send the same batch again
}
for _, r := range res.Refused { // kept with their codes: sent again, they answer the same
	refused(r)
}
```

## The event

| Field | Required | Meaning |
|---|---|---|
| `id` | no | With `source`, the event's identity. Up to 255 bytes. When absent OpenRails gives it a UUIDv7, and a retry then counts again. |
| `source` | no | The id's namespace, as in CloudEvents and OpenMeter. Up to 255 bytes. |
| `customer_id` or `customer_key` | one of them | The customer's id, or your own key for it (`Customers.Update`). |
| `event_type` | yes | What the meters of that `event_type` read. |
| `timestamp` | no | RFC 3339, not ahead; receipt when absent. On this route up to the deployment's raw event retention less a day back (6 days by default), older being refused `usage_expired`, so a retry within raw retention is found and an older one is never counted again ([ids and retries](#ids-and-retries)); a gate's first send up to 35 days back. Places the event in its pricing period and, with no `admitted_at`, in the allowance windows of its time. |
| `properties` | no | Strings, numbers (or numeric strings), booleans and objects of them, at most 4 KiB as compact JSON. A meter reads its value (a decimal, [values](#values)) and dimensions here. |
| `currency` | no | When absent, the one currency the merchant's metered prices price the event type in; required when none prices it, several do, or a price takes any currency. |
| `amount` | no | The cost a dynamic price charges. A major-unit decimal string in the event's currency (`"0.05"`). |
| `invoker` | no | Who acted. |

A batch is 1 to 10,000 events in at most 4 MiB, taken all or none. The answer is `{"refused": [{"index", "id", "status", "error"}]}`: every event not listed is stored, and a refused event is kept with its code. While the event store is out of reach the call answers `503 service_unavailable` and stores nothing; send the same batch again.

## Values

A meter's value is a decimal in its unit, written as the sender writes it: a JSON number (`0.25`, `1200`) or a numeric string (`"0.25"`), up to 6 decimal places. OpenRails reads it exactly, never through floating point, into micro-units: millionths of the unit, as money counts micros. `0.1 + 0.2` GB-hours is 0.3 exactly, priced on the period's total and rounded once. More than 6 decimal places, a negative value or more than 9,007,199,254.740992 (2^53 micro-units, the most one event counts) refuses the event `invalid_param` naming the property; a gate's estimate is refused the same. A count meter counts each event as one unit.

Every quantity OpenRails accepts and reports on the API is an exact major-unit decimal string in the meter's unit (stored internally as `int64` micro-units, up to 6 decimal places): a usage report's `quantity`, an invoice line's `usage.quantity`, a strict admission's `units`, and an allowance line's `capacity`, `used`, `held` and `remaining` on a meter (`"0.25"` is a quarter unit). Catalog documents write quantities in the unit the same way (an allowance's `amount: "0.5"`, `up_to: "1000"`). Choose a unit that keeps a period's total under 9.2 trillion: meter megabytes, which count bytes exactly to the sixth place, rather than bytes. An allowance's amount is at most 2^53 micro-units, about 9 billion of its meter's unit, so a terabyte allowance counts gibibytes (`"1024"`), not bytes.

## Ids and retries

- An event is (`source`, `id`) within the merchant, and names one event of one customer. Sent again, by this route or a gate, it counts once per customer while the deployment keeps raw events (`ClickHouseConfig.EventsKeptDays`, 7 days by default), and is answered as its first copy was: stored, or refused with that copy's code. Within one batch the first copy wins. An event this route finds no copy of that is dated longer ago than raw retention less a day is refused `422 usage_expired`: an earlier copy may have been stored and dropped since, so storing it could count it twice. The rest of its batch is taken. Report older usage through a gate. The same id sent for two customers is a sender error and may count for both.
- An event that does not decode (a field of the wrong type, one the event does not declare, a customer id or timestamp that does not parse) is refused alone, never its batch.
- A changed payload under the same id is not compared: the first copy stands.
- Retry a batch whose answer you did not get with the same ids. Give an id and a `timestamp` to every event you may retry: one with no `timestamp` is dated at its receipt, so a retry after raw retention counts again.
- A gate's capture is its request id from `admit`; `Gate.Record` gives an event with no id a UUIDv7 before it is queued, so the gate's resends count once.

## One event per action, or totals

A sum meter bills the same for one event per action and for one event holding a window's total; a count meter counts events, so it needs one per action (or a `sum` over a `requests` property). Give a total a stable id per window, such as `<app>:<meter>:<window start>`, date it inside the window, and keep windows to an hour or less.

## Switching from Stripe meters

| Stripe | OpenRails |
|---|---|
| Meter events, one form-encoded event a call; or the v2 meter event stream's `{"events": [...]}` with a session token | `POST /v1/usage/events` with JSON `{"events": [...]}`, no session |
| `identifier` | `id` |
| `event_name` | `event_type` |
| `payload` | `properties` |
| `payload.stripe_customer_id` (`cus_…`) | `customer_id` (your customer's id) or `customer_key` |
| `timestamp`, Unix seconds in v1 | `timestamp`, RFC 3339 |
| `payload.value` | `properties.value`: a meter reads `value` by default; decimals as sent |

Each meter: `event_name` is `event_type`; `default_aggregation.formula` is `aggregation`; `value_settings.event_payload_key` is `value_property`, dropped when it was `value`; `customer_mapping` goes; `display_name` becomes the meter's key.

## Switching from OpenMeter

| OpenMeter | OpenRails |
|---|---|
| Its events endpoint, one CloudEvent or an array | `POST /v1/usage/events` with `{"events": [...]}` |
| `id`, `source` | `id`, `source`, deduplicated the same way |
| `type` | `event_type` |
| `subject` | `customer_id`, or `customer_key` for your own subject key |
| `time` | `timestamp` |
| `data` | `properties` |
| `specversion`, `datacontenttype` | dropped |

Meters keep OpenMeter v3's fields: `key`, `event_type`, `aggregation`, `value_property` and `dimensions`, JSONPath included (`$.usage.tokens`). From v1, camelCase becomes snake_case, `groupBy` becomes `dimensions` and `SUM` becomes `sum`; a feature's meter filters become the metered price's `filter`.

## Correcting events

To correct a usage event while its billing period is still open (before its usage invoice is issued), use `PUT /v1/usage/events/{id}` (`Usage().AmendEvent`) to replace mutable fields or `POST /v1/usage/events/{id}/void` (`Usage().VoidEvent`) to cancel it, each with an `Idempotency-Key` (`openrails.WithIdempotencyKey`). Events in closed billing periods cannot be amended or voided.

## Not offered

- Negative values: a total below what posted never credits.
- `max`, `unique_count` and `latest` as billed aggregations; `avg`.
- Listing raw events: read usage reports (`GET /v1/customers/{customer_id}/usage`).
