# Merchant configuration and PSPs

A merchant's configuration is its display name, settings, notices, PSPs and custodians, credentials included. It lives in a file (`Config.Merchants` embedded, the manifest standalone), read at startup and read-only, or in Vault when the deployment names a KV mount, where staff and these methods edit it live ([standalone.md](standalone.md#vault)). PostgreSQL never holds it.

Every catalog and configuration change is kept in the configuration history, never pruned, and `GET /v1/merchant/changes` reads it newest first: a `LogEntry` names the object, the action, the actor (`staff:<id>`, or `file` or `vault` for an edit made outside OpenRails, found when the configuration loads), how it arrived and the fields' values before and after. A credential reads `"changed"`, never its value. A product's entries carry its revision, so `GET /v1/merchant/changes` with `ObjectType` `product` and its key answers which revision added a key, and when. A price change's payload adds `move: {price_id, archived}` when its key moves, saying which price it names from then, or none once archived. A move without another price change has its own `move` entry; `GET /v1/catalog/prices/{id}/history` reads both.

A merchant document, as `Config.Merchants` reads it and the server's manifest nests under `merchants.<slug>`, with one PSP on each rail:

```yaml guide:psps
psps:
  nmi-main: # your name for the account; any key
    rail: nmi
    environment: sandbox # live (the default) | test | sandbox
    gateway_id: "1234567" # the NMI dashboard's Gateway ID
    tokenization_key: your-public-collect-js-key
    secrets:
      security_key: your-private-security-key
      webhook_signing_secret: your-webhook-signing-key
  stripe:
    rail: stripe
    environment: test # live | test; the keys' prefixes must agree
    account_id: acct_1Example0Account0
    publishable_key: pk_test_your-key # Elements, Apple Pay and Google Pay
    secrets:
      secret_key: sk_test_your-key # or a restricted rk_test_ key
      webhook_signing_secret: whsec_your-secret
  ccbill:
    rail: ccbill
    environment: sandbox # live | sandbox
    client_accnum: "900000" # quoted: YAML reads 0000 as 0
    client_subacc: "0000"
    secrets:
      salt: your-flexform-salt
      datalink_username: your-datalink-user # optional pair: cancels and reads
      datalink_password: your-datalink-password
  solana:
    rail: solana
    environment: devnet # mainnet | devnet | testnet
    treasury: 9hSR6S7WPtxmTojgo6GG3k4yDPecgJY292j7xrsUGWBu # where every payment lands
```

A document may also name the endpoints its customers' notices go to, in any mode, embedded included: your notification service's producer routes, `POST {url}/notifications/{producer}`, each batch signed per [Standard Webhooks](https://www.standardwebhooks.com) with the secret both sides hold. A customer of an issuer `issuers` names goes to that entry; any other to `url`, the default. Every customer is addressed by its customer ID; the inbox delivers to the users it knows, by its own rules. A customer no endpoint takes is published to the embedded host's `Deps.Notifications` when it addresses them, else emailed direct ([customer messages](guide.md#customer-messages)). A merchant several hosts share names each host's inbox here, by issuer. An endpoint reaches a public address, or loopback; `producer` defaults to `openrails`. `operators` are the inbox user IDs told of the merchant's incidents, through the default endpoint ([incidents](architecture/incidents.md)).

```yaml guide:notifications
notifications:
  url: https://accounts.example/api/inbox # where the inbox handler is mounted; https, or http on loopback
  operators: [0193f1a2-7c4e-7d10-9b3a-5f2e8c1d4a60] # inbox users told of incidents
  secrets:
    signing_secret: whsec_eW91ci0yNC10by02NC1yYW5kb20tYnl0ZXM= # whsec_ and the base64 of 24-64 random bytes
  issuers: # a second host sharing the merchant: its customers go to its own inbox
    - issuer: https://auth.second.example
      url: https://second.example/api/inbox
      secrets:
        signing_secret: whsec_c2Vjb25kLWhvc3QtMjQtdG8tNjQtcmFuZG9tLWJ5dGVz
```

It may also name where your app is told that the merchant's event log has new facts ([event notices](client.md#events)):

```yaml guide:event-notices
event_notices:
  url: https://shop.example/openrails/events # https, or http on loopback
  secrets:
    signing_secret: whsec_eW91ci0yNC10by02NC1yYW5kb20tYnl0ZXM= # whsec_ and the base64 of 24-64 random bytes
```

`openrails.ParseMerchantDocument` reads one, with its required `slug`, and returns the stale or retired fields it ignored for you to log. A field that nearly spells a key ("did you mean"), duplicate fields, several documents, anchors and tags are refused. Keep secrets out of the committed file: Vault, or a file mounted from a secret, supplies them ([standalone.md](standalone.md#configuration-reference)).

**Environments.** Each PSP declares whether it moves real money; omitted, it is the rail's real-money one, so production declares none. NMI: `live`, `test` (an account in test mode), `sandbox` (sandbox.nmi.com). Stripe: `live`, `test` (key prefixes must agree). CCBill: `live`, `sandbox`. Solana: `mainnet`, `devnet`, `testnet`. A merchant may mix them. OpenRails asks the provider when a PSP's credentials are given or change and when it is armed: NMI's `test_mode_status`, Solana's genesis hash on every RPC endpoint, and Stripe's `api.stripe.com/v1/account` against `account_id`, plus `api.stripe.com/v1/balance` for a test key. The answer stands until then, so an account switched to another environment afterwards keeps its old verdict: give test and live their own accounts. A PSP whose answer disagrees stays disarmed: reads work, writes fail before any byte is sent, and the `openrails_psp_posture` probe reports it. CCBill's sandbox has no signal, so its writes are always refused.

**Webhooks.** Each provider posts to `/v1/webhooks/{rail}/{account_id}` (beneath the mount when embedded). `{rail}` is `nmi`, `stripe`, `ccbill` or `basistheory`, never a PSP key, and `{account_id}` is the PSP's account fields joined with `-`. The account resolves the merchant, its own secret verifies the delivery, and the payload's account must agree. A CCBill PSP with a webhook token takes `/v1/webhooks/ccbill/{account_id}/{token}` ([CCBill](#ccbill)). Rotating a signing secret keeps the old one for 24 hours; `retire_webhook_overlap` on `PATCH /v1/merchant/psps/{id}` refuses it at once.

A card PSP (NMI, Stripe, CCBill) may declare `dispute_ratio_limit`, its acquirer's limit on a month's chargebacks over settled sales as a percentage (`"0.9%"`): it is monitored like the card networks' programs.

### NMI

`gateway_id` is the dashboard's **Gateway ID**: the merchant account itself, not the reseller, and not readable from the key, so declare it. `security_key` is the private API key, `tokenization_key` the public Collect.js key (the browser tokenizes; OpenRails sees only a token). `card_entry: server` takes card numbers server side instead. A second live NMI PSP holding a key another one holds is the same account twice: it stays disarmed and `consistency.duplicate_gateway_account` names it. In the NMI dashboard, add a webhook to `/v1/webhooks/nmi/{account_id}` (the Gateway ID) signed with `webhook_signing_secret`, and enable exactly these 14 events:

- `recurring.subscription.add`, `.update`, `.delete`
- `transaction.sale.success`, `.failure`, `.unknown`
- `transaction.refund.success`, `.failure`
- `transaction.void.success`, `.failure`
- `chargeback.batch.complete`
- `acu.summary.automaticallyupdated`, `.closedaccount`, `.contactcustomer` (with NMI's Automatic Card Updater)

NMI sends `chargeback.batch.complete` only for processors that report chargebacks: confirm yours does, or a PSP's dispute ratio reads 0% with no data behind it (`GET /v1/metrics/dispute-programs` says whether any dispute was reported).

Each NMI decline costs a fee; OpenRails retries renewals sparsely. A legacy NMI schedule keeps billing at NMI; OpenRails mirrors it and retries its declines. NMI files many declines under a catch-all code (200, 260, 300) and says what they mean only in the response text; OpenRails reads it, so an issuer that refuses your merchant category ("Issuer Declined MCC") or a stolen card is not retried.

An expired or reissued card waits for a new one. NMI's Automatic Card Updater can supply it, but it is a paid add-on your reseller (ISO) enables on the gateway; ask them to enable it, then in the merchant portal (Options, Settings, Transaction Options, Automatic Card Updater) tick both the Customer Vault and "All Active Recurring Subscriptions": without the latter the updater never touches a schedule. Subscribe the webhook to the three `acu.summary` events above. It runs on its own schedule (monthly by default), not on a decline: when its summary names a card, OpenRails reads the vault, and a subscription waiting on that card resumes on the new one. A closed account or "contact customer" result asks the customer for another card and never cancels. NMI pauses that schedule; once its renewal goes uncharged, the subscription waits for another card (`awaiting_method`), as after a decline that needs one. NMI's API reports no updater setting: its Query API (`report_type=account_updater`) lists vault records the updater changed, which shows that it ran, not that it is enabled, so confirm the settings with your reseller.

### Stripe

`account_id` is your `acct_…`; the key is checked against it, and a key of another account never arms. `secret_key` may be a restricted key with read access to its own account (`api.stripe.com/v1/account`; Stripe's refusal, which the posture probe reports, names the permission) and these permissions: `customer_write`, `payment_intent_write`, `setup_intent_write`, `payment_method_write`, `charge_write` (refunds), `subscription_write`, `invoice_write`, `checkout_session_write`, `customer_portal_write`, `webhook_write`, `payment_method_domain_write`, `product_read`, `plan_read` (prices), `dispute_read`, `event_read`, and `balance_read` on a test key.

OpenRails registers the webhook endpoint itself when the configuration is in Vault, pinned to its Stripe API version, and keeps its events current. With a file it cannot keep the new signing secret, so register the endpoint once in the dashboard at `/v1/webhooks/stripe/{account_id}` and declare its `whsec_…`; until then a `psp.webhooks` incident names what to register. Each endpoint it manages carries `openrails_database`, the database that manages it: a pass that finds another database's endpoint on the account (two deployments, or a copy, on one Stripe account) raises a critical `config.foreign_database` incident and changes none of the account's endpoints. With a `publishable_key`, cards are taken in Stripe Elements (one PaymentIntent charges and saves the card; 3-D Secure in the page) and the payment page offers Apple Pay and Google Pay. Without one, one-off invoices pay on a Stripe-hosted Checkout session. Saved Stripe cards are managed in Stripe's billing portal.

### CCBill

The PSP key and rail are both `ccbill`. Declare `client_accnum` and `client_subacc` (quoted), the FlexForm `salt`, and optionally the DataLink pair, without which merchant cancels, refunds and reads cannot run. CCBill owns the vault and the rebill schedule. Each price links a FlexForm (`flex_id` and `recurring_billing_option_id` in the catalog's `provider_prices`); an invoice sells it by redirect. CCBill signs nothing, so declare a `webhook_token` secret (32 or more of `A-Z`, `a-z`, `0-9`, `_` and `-`) and register `/v1/webhooks/ccbill/{account_id}/{token}` as the Webhook URL in CCBill's admin, the account being `client_accnum-client_subacc`; CCBill appends its own query, so the token is the path's last segment. A delivery must come from CCBill's published source ranges and carry the token, and the payload's account must match; a missing or wrong token is `401 authentication_required`. Without a token the PSP takes only `/v1/webhooks/ccbill/{account_id}`, as before, and refuses the token URL. To add one to a PSP CCBill already calls: declare the token with the setting `require_webhook_token: false` (deliveries to the old URL are then still admitted, each logged as a warning), change the URL in CCBill, then remove the setting. Without a token, or with `require_webhook_token: false`, the source-address check is all that stands, and anything that can set `X-Forwarded-For` through a trusted hop can forge it (Cloudflare's published ranges are trusted by default, so a request sent through Cloudflare may name a CCBill address): keep the transition short. Your proxy, ingress and CDN access logs record the full path: mask the token segment there too, since only OpenRails' own request log masks it. A tokenless delivery is refused when any PSP of the account requires a token, so a live and a sandbox PSP sharing an account each declare their own, even when they belong to different merchants. While a PSP runs with `require_webhook_token: false` beside a token-less PSP on the same account, a tokenless delivery verifies for both and is refused 500 until one of them requires its token. A rotated token keeps the old one for 24 hours, like a signing secret; in a file, declare the old one as `webhook_token_previous` with `webhook_overlap_expires_at`. DataLink refunds a subscription's one charge, whole, which cancels it; any other refund goes through CCBill's own admin (`refund_unsupported`). A card checkout can keep CCBill back as a fallback ([invoices](client.md#invoices-and-checkout)).

### Solana

Solana is self-custody: `treasury` is the wallet every payment lands in, and OpenRails never holds its key. One-time payments use Solana Pay; subscriptions use the on-chain Subscriptions Delegation Program, pulled each period by the deployment's crankers (`solana.crankers`, or `Config.Solana`), which pay the fees and never receive money. Without a cranker, one-time payments work and recurring Solana prices are refused. `rpc_url`, a secret, is tried before the network's public endpoint. Prices are in USD and quoted in the merchant's accepted tokens at purchase; devnet and testnet fall back to $1.00 parity when the price feed is unavailable.

**Settings** (`billing.MerchantSettings`, flat on the merchant in a file): `profile` (`support_url`, `subscribe_url`, `billing_url`, `from_email`, `logo_url`, `terms_url`, `privacy_url`, `statement_descriptor`), `psp_routing`, `dunning_policy`, `resumed_attempts_per_day` (the daily cap on attempts of [resumed dunning cases](architecture/dunning.md), default 50), `usage_billing` (per currency: `credit_limit`, `minimum_invoice_amount`, `collection_threshold`, the credit limit when absent, and `delinquency_floor`, one unit of the currency when absent), `billing_policy`, arrears (`arrears_grace_days`, `billing_period_boundary`), `reprice_notice_window_days`, `balance_notices` (`low_amounts`: the default low-balance amount per merchant unit (only units are held); `due_amounts`: the default amount-due line per registry currency, at or over which `receivable.high` is told), `checkout` (`embed_origins`, and `billing_fields`, [what a card form asks for](client.md#invoices-and-checkout)), `provider_refund_access`, `fraud_warning_refund`, `delegated_invoker_wasted_spend_limits`, `currencies` and `accounting.timezone` (the IANA zone whose days and months MRR reports, spend and usage history group in; default UTC. Usage and running charges post at the end of each `billing_period_boundary` period, not daily) and `accounting.basis` (`accrual`, the default, or `cash`: which view of revenue leads the overview's Revenue charts, recognised revenue or cash collected; both read the same postings). Rollups and usage history are kept in UTC quarter hours, so a change regroups every day and month, past ones too, exactly in any zone. Posted books keep their effective instants and never change. `from_email` is one mailbox, bare or named. Day counts (`arrears_grace_days`, `reprice_notice_window_days`, a billing policy's `delinquency_grace_days`) are 0 to 3650. Beside the settings, the merchant's `messages` document configures its [customer messages](client.md#customer-messages).

`psp_routing` picks one PSP before a purchase is attempted: ordered rules (`currency`, `product`, `price`, `mode`), first match wins, and its `prefer` list ranks the only PSPs it allows. Without a matching rule: stripe, nmi, ccbill, solana, the first that can serve the price; a provider price always uses its own PSP. Only PSPs that take new payments are considered (`PSP.TakesNewPayments`): a rail's name resolves to its one PSP that does, a PSP keyed like the rail first while it is on; none on refuses the checkout. A PSP that is off keeps renewing its subscriptions, and refunds and webhooks still work. Fallback is pre-charge only: a decline never moves to a second processor. Renewals follow it too: a subscription paying with a card a Basis Theory vault holds (yours or `platform`) moves to the preferred PSP when its customer next chooses a card for it ([cards](architecture/payment-methods.md#charging-under-a-mandate)).

`currencies` declares the merchant's own units (`billing.MerchantCurrency`: credits, API tokens, an in-game currency), at most 32: a `code` of 4 to 12 upper-case letters or digits starting with a letter that is not in OpenRails' registry (three-letter codes are ISO 4217's), a `name`, a `symbol` without a currency sign (the code when omitted) and a `scale` from 0 (whole units, the default) to 6, so `{code: GOLD, name: Gold coins, symbol: 🪙}` counts whole coins. A unit joins the registry for that merchant alone; `GET /v1/me/config` lists it beside `GET /v1/config`'s registry, and a balance in it names it in its `unit`. It is bought, given and spent ([credits](client.md#credits)), by usage and running charges in it, but never money: the money settings above refuse it with `merchant_unit_unsupported`, a credit limit in it is `currency_unsupported`, and a declaration that names a registry currency or breaks these rules is refused like any other invalid settings. Once a balance, price or wallet grant counts a unit, an edit may neither remove it nor change its scale.

## Billing policies and trust tiers

**Amounts.** A merchant document, the file or its Vault document, writes every amount in major units with its currency (`net_paid_amount: 5 USD`, `outstanding_cap_amount: 20 USD`, a merchant's unit to six places, `amount: 1.5 CREDITS`), exactly, as a catalog document does: the integer form is refused naming the written amount it means. An entry names no currency of its own: it takes it from its amounts, which must agree, so a usage billing currency, a low-balance amount, a trust tier requirement, a billing policy and its levels (whose amounts are in the policy's one currency) and a spend window (`bad_spend_windows`, `delegated_invoker_wasted_spend_limits`) write none, and a separate `currency` or `policy_currency` beside them is refused. A requirement of days alone writes its currency with a zero amount (`{net_paid_amount: 0 USD, days_since_first_payment: 7}`). The configuration API (`PATCH /v1/merchant/configuration`) takes native units with each entry's currency. A Vault document an earlier build stored with native amounts is refused; `openrails merchants rewrite-config --apply` rewrites it once ([upgrades](standalone.md#upgrades-and-migrations)).

**Billing policy.** `billing_policy` sets what a customer may owe in its amounts' currency and its collection, delinquency and failed-usage terms: `outstanding_cap_amount` (the credit line on arrears; 0 allows none, absent defers to `usage_billing`'s `credit_limit`), `collection_threshold_amount`, `delinquency_grace_days`, `delinquency_amount_floor` and `bad_spend_windows` (grace windows for failed usage, whose lengths nest across the base and every level: each `window_seconds` divides every longer one, a key keeps one length, and none runs longer than 62 days (5356800); a window counts under the smallest grace it saw, so a raised grace applies from the next window). Its terms apply to every customer. Each of its `levels` names a trust tier (`tier`, the customer's in the request's currency) or an entitlement the customer holds (`entitlement`), and the terms it overrides; the levels a customer qualifies for apply in list order, a later one winning field by field, so an entitlement level after a tier level overrides it. A customer's own credit limit, which staff set (`Customers.Update`'s `credit_limits`), wins over any cap; to treat one customer differently, assign it a tier or grant it an entitlement. The balance check enforces available funds and arrears separately from resource quotas. The keys `billing_policies` and `billing_policy_bindings` are refused; `openrails merchants rewrite-config` rewrites a Vault document's ([upgrades](standalone.md#upgrades-and-migrations)).

**Trust tiers.** The merchant declares `trust_tiers` in ascending order. A customer's settled payments, reversals, and first-paid age determine the highest tier it earns per currency. A tier staff assign (`trust_levels`) is a floor: the customer is at the higher of it and the tier it earns, in the declared order, and an assigned tier the merchant does not declare outranks the declared ones. Lowering a customer goes through its own credit line. Payment updates and the billing pass maintain the effective tier. Changed rules take effect at once and the tiers are recomputed under them after, a page at a time; until then, and while a replica serving other rules than the active ones records a payment, a tier keeps the last value earned; a customer whose first tier is still pending is refused alone at admission (`503 trust_tier_pending`), and its reported usage, failed requests included, counts in the default tier. Gates read it in their views. An allowance's `tier` level qualifies on the declared tier the customer earns as well as the one assigned, so an assignment never lowers it; a level may name a tier the merchant does not declare, which only a customer at exactly that tier meets, and such a tier meets no other tier's level; a declared tier a level names cannot be removed from `trust_tiers` until the level goes. Rated-spend allowances read the tiers in the cap's own currency, so choosing another request currency cannot bypass the quota; other allowances read every currency's.

```yaml guide:trust-tiers
billing_policy:
  outstanding_cap_amount: 0 USD # a new customer owes nothing
  levels: # in list order, a later level winning field by field
    - {tier: tier-1, outstanding_cap_amount: 50 USD, collection_threshold_amount: 20 USD}
    - {tier: tier-2, outstanding_cap_amount: 500 USD, collection_threshold_amount: 100 USD}
    - {entitlement: enterprise, outstanding_cap_amount: 100000 USD, delinquency_grace_days: 30}
trust_tiers: # lowest first
  - name: tier-1
    requirements: [{net_paid_amount: 5 USD}] # $5 paid
  - name: tier-2
    requirements: [{net_paid_amount: 50 USD, days_since_first_payment: 7}] # $50 and a week
```

For a $100 monthly spend cap on the free tier, declare an allowance on the rated-spend meter whose base is the cap and whose level raises it for the next tier: `spend-cap: {meter: rated-spend, amount: "100 USD", usage_period: {interval: "1 month"}, levels: [{tier: tier-1, amount: "1000 USD"}]}`.
