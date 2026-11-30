# Reporting

Reporting is the metrics engine and the merchant dashboard. The engine answers a merchant's analytics questions (cash, payments, subscriptions, churn, declines, renewals, usage, credit, webhook health, findings) from OpenRails' own tables. An in-code registry of measures and dimensions validates a JSON query and compiles it to parameterized SQL, so no client string ever becomes SQL. It serves the console's dashboard, reports and ops signals, hosts through the Go client, and any agent holding a metrics credential. Each merchant has one saved dashboard: a grid of widgets, each a metrics query with a visualization and a position. The console's home page draws it; hosts read and replace it through the Go client. A merchant that saved none gets the health overview, built in code from what its data shows it sells. Every widget's query passes the metrics validator before every save, so a saved dashboard holds only queries the engine accepts at that time.

## Concepts

- **Measure**: a named aggregate with a class (`additive`, `distinct`, `ratio`, `difference`, `snapshot`), a unit (`money`, `count`, `ratio`, `days`, `seconds`), a group (`business` or `ops`), a direction (`up_is_good`, `down_is_good`, `neutral`), thresholds (a value and label a chart draws across it) and the dimensions it allows. Internal measures are components of others and cannot be requested.
- **Funnel**: one measure per fact, split by an outcome or kind dimension, never a measure per outcome. `attempts` (`outcome`: approved, declined), `purchases` (approved, recovered, failed, open), `rebills` (approved, recovered, lost, open, unobserved), `checkouts` (`outcome`: paid, abandoned, open; `step`: created, opened, submitted, paid), `payments` (`payment_kind`) and `cash` (`cash_kind`) are funnels.
- **Slice**: a funnel measure restricted to dimension values (`Slice{"outcome": {"approved", "recovered"}}`). A rate is a ratio measure whose `NumSlice` and `DenSlice` slice its funnel; the registry builds each slice as an internal measure from the funnel's `Agg` and the dimension's own SQL expression, so a rate and the dimension it slices cannot disagree. A sliced rate allows its funnel's dimensions less the sliced ones unless it declares its own.
- **Dimension**: a group-by and filter axis: a closed `Values` list, a `Parse` for typed ids (`product_id`, `price_id`, `customer`), or free text. A family may give a dimension its own values (`DimValues`): `outcome` and `kind` differ by measure, and `/schema` lists them per measure as `dim_values`. `time` groups by the query's `grain`.
- **Family**: the source a leaf measure reads, such as `payments`, `mrr`, `mrr_movements`, `attempts`, `rebill_cycles`, `usage_charged` or `findings`. One statement runs per family a query touches.
- **Range**: `{from, to}` as inclusive days in the merchant's accounting timezone or RFC 3339 `[from, to)`, `{last: "7d"}` (`Nh` ending now, `Nd|Nw|Nm|Ny` ending today there) or `{next: "12w"}` (starting today, for what is scheduled).
- **Calendar**: days, weeks, months, quarters and years start at midnight in the merchant's `accounting.timezone` (UTC when unset). Every family groups its rows there (`date_trunc` with the zone), so a change of zone regroups the past too. Where clocks change at midnight, a day starts at its first instant (the transition), as PostgreSQL resolves it; the engine computes each period from its date (`calendarutil.DayStart`), never by moving a wall clock. A time cell is the bucket's start as a UTC instant and the result names the zone (`timezone`). Usage history is kept by UTC quarter hour; ClickHouse groups the quarter hours into the zone's days as it reads them, so a change of zone regroups it too, exactly in any zone (every UTC offset is a whole number of quarter hours). A family read from a daily rollup kept per UTC date (`Calendar`: network activity, webhook health) groups each row as its own date, and the measure catalogue marks the measures reading one `utc_days`; the console says so on their titles. A zone PostgreSQL's zone database lacks opens `consistency.merchant_config.accounting_timezone` when the configuration loads, and the merchant's days are UTC's until it knows it.
- **Grain**: `day`, `week`, `month`, `quarter`, `year`, or `auto`: day up to 45 days, week up to 26 weeks, then month. The result names the grain used.
- **Plan**: a validated, compilable query (`metrics.Plan`).
- **Compare**: `previous_period` runs the same plan over the preceding window of equal length, `previous_year` over the same window a year before.
- **Deferred**: `metrics.Deferred` lists the measures later work builds; naming one is refused as planned. Any other unknown name is refused with a did-you-mean.
- **Widget** (`billing.DashboardWidget`): `id`, `title`, `viz`, `query` (a `billing.QueryMetricsParams`), `grid` and `fixed_range`.
- **Viz**: one of `dashboard.VizTypes`: `kpi`, `forecast`, `stat`, `line`, `area`, `bar`, `donut`, `table`, `cohort`, `funnel`, `heading`, `programs`.
- **Grid** (`billing.DashboardGrid`): `x`, `y`, `w`, `h` on the console's react-grid-layout grid.
- **Fixed range**: the widget keeps its query's own range; other widgets follow the console's range picker, their saved range the default.
- **Layout**: the merchant's ordered widget list, stored whole.
- **Profile** (`billing.DashboardProfile`): whether the merchant has subscriptions, card payments, metered usage, purchased credits and checkouts, read from data presence by `GetDashboardProfile`.
- **Health overview**: `DefaultWidgets(profile)`, answered with `is_default: true` and the profile while nothing is saved.

## Measures

Business measures: `cash`, `payments`, `refund_rate`, `chargeback_rate`, `vamp_ratio`, `ecm_ratio`, `disputes`, `dispute_win_rate`, `fraud_reports`, `mrr`, `cmrr`, `unconfirmed_mrr`, `subscribers`, `members`, `mrr_movements`, `subscriber_movements`, `scheduled_mrr`, `renewals_due`, `expected_cancel_rate`, `expected_rebill_rate`, `expected_renewal_revenue`, `cancellations`, `subscriber_churn_rate`, `nrr`, `grr`, `cohort_retention`, `arpa`, `ltv`, `mrr_at_risk`, `at_risk_recovery_rate`, `attempts`, `authorization_rate`, `issuer_discretion_decline_rate`, `purchases`, `rebills`, `rebill_rate`, `dunning_recovery_rate`, `first_try_rebill_approval_rate`, `credits_sold`, `repeat_topup_rate`, `usage_charged`, `usage_units`, `active_customers`, `limits_reached`, `recognized_revenue`, `balance`, `scheduled_revenue`, `customers_at_depletion_risk`, `checkouts`, `checkout_value`, `checkout_conversion_rate`, `checkout_submission_rate`, `checkout_customers`, `customer_conversion_rate`, `sales`, `sales_customers`, `repeat_purchase_rate`, `unpriced_subscriptions` and `unpriced_purchases`. `GET /v1/metrics/schema` gives each one's formula and dimensions.

Recurring measures read the MRR facts ([MRR](mrr.md)) as of the query's instant, so a scheduled movement counts from its date; never `subscriptions`. Each family is one statement over an index on the merchant and an instant, and a result's figures are cached for `metrics.CacheTTL` (60 seconds) by merchant and plan, in Redis when configured (each read still reports the known-throughs at it, step 5):

- `mrr` and `subscribers` (customers with MRR) at an edge are the movements before it, summed in one range scan numbered by the edges each row precedes (`width_bucket`); by `product_id`, the lines (`subscribers` then counts the product's subscriptions). Without a currency, `subscribers` counts each customer once (`customer_logo_delta`). `arpa` is `mrr` over `subscribers` per currency.
- `mrr_movements` and `subscriber_movements` sum the movements by `movement` (new, expansion, contraction, churn, reactivation, correction); their totals are net new MRR and net new subscribers.
- The opening base of a period is the customers with MRR at its start: a movement in the period is the base's unless its customer gained MRR from none earlier in it. A customer who comes back within the period is not in it.
- `subscriber_churn_rate` is the period's own churn: the base's customers whose MRR went to none in it over the base less those a prune took out (neither churned nor retained), by `churn_type` (voluntary, chargeback, involuntary for a failed payment, unknown for an end no one recorded a reason for, each type alone), read as a monthly rate: a period of m calendar months in the accounting timezone (each month counting the share of its days covered) with rate p reads 1 − (1 − p)^(1/m), so a calendar month reads as counted. By `psp` it counts subscriptions, from the movement lines and each line's subscription's PSP: of those adding MRR on the PSP as the period began, the share whose MRR there went to none in it; a loss its movement replaces, on any PSP (a cancel and its replacement in one transaction), is churn on neither. The PSPs' rates do not sum to the overall rate, which counts customers.
- `ltv` is `arpa` over the monthly churn of the three months ending at each bucket's end (the range's end without time), at every grain, so a short bucket's LTV is not its own few days' churn (the `trailing` kind: one window per bucket).
- `nrr` and `grr` divide the base's MRR at the period's start, plus (`nrr` only) its expansion and less its contraction and churn in the period, by that MRR. A correction (a prune or its undo) is neither churn nor retained: it leaves the base.
- `cohort_retention` is each cohort (the customers who first had MRR in a month) at the end of each month since, by `cohort` and `months_since_start`. Basis subscribers (default) divides its members with MRR by the members it acquired (the movements by `cohort_at`), so it never passes 100%; basis mrr divides their MRR by their MRR at the end of month 0 and passes 100% with expansion. It takes no time grouping: the range picks the cohorts.
- `scheduled_mrr` is what is still to happen, by when it takes effect and `movement`: the scheduled movements ahead (churn: a cancellation at period end, whatever MRR its customer keeps) and the scheduled changes a renewal will bill, priced now (contraction or expansion); a forward range is `{next: "12w"}`.
- `cmrr` (committed MRR) at t is `mrr` at t less what was scheduled by t to leave after it, so a series reads what was committed as known at each point: each subscription with a cancel decision made by t and not reversed by then (`subscription_cancellations`; an imported canceled subscription records its decision at its `canceled_at`, else at the import while its access runs, so a read at the import's as_of counts it), at its MRR at t (its movement lines before t), and each downgrade created before t and neither applied nor canceled by then (`scheduled_changes`), on a subscription with no such cancel, by how far its MRR at t exceeds the target's (`billing.price_mrr` at the change's seats, else the subscription's). A blocked or skipped migration move never counts. The cancels are summed as events before each edge (a line from the later of it and the decision, less at the reversal); the downgrades are read at each edge.
- `renewals_due` is what live subscriptions will charge at their next renewal, by when it is due and after the query's instant: each subscription adding MRR with no end scheduled (`subscription_mrr`), at its `current_period_ends_at` (a provider-run one's as converge mirrors its schedule), its price's amount times its seats, or a scheduled change's target and seats when it applies at that renewal; read it with `range.next`.
- `expected_renewal_revenue` is `renewals_due` × (1 − `expected_cancel_rate`) × `expected_rebill_rate`: the cash existing subscribers are expected to bring, new sales left out. `expected_cancel_rate` is `subscriber_churn_rate`'s voluntary churn and `expected_rebill_rate` is `rebill_rate`, both over the three months before the range (the `prior` leaves: `trailing` with that window for every bucket, a flow over it repeated in each bucket); each such result column names those months as its `period`. A rate without observed history is null (renewals nobody observed are none), and so is the forecast. The formula is no standard, so the overview's tile carries both rates and their months in its figure's tooltip. It looks ahead, so a stale PSP never holds it back.
- An import may land what its source did not know: `unpriced_subscriptions` counts the subscriptions at an instant whose price is unknown (from `subscriptions`: `mrr` leaves them out), `unpriced_purchases` the imported sales without an amount by when they were paid (`cash` and `recognized_revenue` leave them out). Unknown is counted, never valued at zero. An imported admin grant of unknown start counts in `entitled_customers` from when OpenRails recorded it, never before.
- `cancellations` counts cancel decisions (`subscription_cancellations`, kept for good: each move into canceled dated by its writer's clock), by `cancel_type` and `reversed` (a resume took it back since).
- `mrr_at_risk` at an edge before the query's instant is the at-risk episodes open there (reason `any`, one per case, counts each subscription once); from that instant on it is state (`billing.mrr_risk_now`), `card_expiring` and `delinquent` included, which have no history. Filtered to several reasons it counts each subscription once among them. The overview's tile is dunning and `card_expiring`: `unverified` is not risk.
- `unconfirmed_mrr` at t is the MRR of the subscriptions `unverified` at t (awaiting their provider or unconfirmed by a read), from their status history (`subscription_status_transitions`; before its first record a subscription reads that status) and their movement lines, summed as events like `cmrr`'s cancels.
- `members` at t counts the customers holding a live window of a product granting a key, each once, in the first `member_state` that holds: `at_risk` (a subscription `past_due` or `awaiting_method`, a renewing one whose card expires by its period's end, or the customer delinquent), `cancel_scheduled`, `unconfirmed` (`unverified`), `first_month_new`, `first_month_returning`, `tenure_unknown` (a first period whose start or an earlier one's was not recorded), `established`, `no_subscription` (grants, comps, purchases). A member's state changes only where a fact does (a window, a status, a card version, delinquency), so each stretch between them is read once and counted at the edges it covers; an edge after the query's instant reads it. Members and unconfirmed MRR are OpenRails' own record, never held back by a stale PSP. `at_risk_recovery_rate` sums the cases closed recovered or churned by `closed_at`.

Revenue is read on both bases from the same postings, and nothing is stored per basis ([books](books.md)):

- `cash` is cash income, signed by `cash_kind`: a payment and a won dispute add, a refund, a chargeback and a processor fee subtract; its total is net cash. Payments and their reversals are `payments` rows, read by `(merchant_id, purchased_at)`; a fee is a `processor_fee` or `chargeback_fee` leg on a PSP's `cash_clearing` in `ledger_daily` (Stripe's; NMI and CCBill fees are not read). On `cash` and `payments`, `account` is the revenue account the payment's bill funds: `usage_revenue` for a usage invoice's or a bill of credit lines only, `subscription_revenue` for a subscription's, else `one_time_revenue`.
- `recognized_revenue` is the accrual basis: the general ledger's income-statement accounts in `ledger_daily`, credits less debits, by `account`: `subscription_revenue`, `one_time_revenue`, `usage_revenue` and `breakage_revenue` add; `refunds`, `chargebacks`, `revenue_adjustments`, `promotional_credit` and `bad_debt` subtract. Its total is net revenue. Each posting counts when it takes effect: a month's recognition on its last instant, so in that month in the accounting timezone. By `transfer_type`, breakage splits into expiry (`credit_breakage`) and revocation (`credit_forfeited`); by `product_id`, where the posting names one.
- `balance` is an account at t on its normal side, by `account`: `deferred_revenue`, `deferred_revenue_credit` (prepaid credit, in money), `usage_receivable`, `allowance_doubtful`, `unapplied_cash` and the units book's `customer_units` (credit held, per unit at face). It is `ledger_type_totals` less the `ledger_daily` flows from t (`compileLedgerBalance`, then `foldBalance` runs the buckets forward). A query groups it by `account` or filters it to one (`Per`; otherwise `dimension_required`).
- `scheduled_revenue` is deferred revenue's forward waterfall: what the live `revenue_schedules` will recognise, dated as each recognition will post (`books.RunoffOf`, the recognition job's own steps), by `account` and `product_id`; read it with `range.next`. It grows with live subscriptions, so its results are cached like the MRR measures' (`metrics.CacheTTL`); the rollup reads are not. Prepaid credit has none: it is released as it is spent.
- `credits_sold` is money paid for credit lots: the credit-issue legs into `deferred_revenue_credit` in `ledger_daily` (`cash_applied`, or `opening_balance` for an import that declared what was paid), by currency and product.
- The general ledger starts when a merchant's first payment was booked; money from before appears once the books' rebuild books it. Its flows are kept by UTC quarter hour, so an RFC 3339 range reads whole quarter hours, and every zone's days are exact.
- `accounting.basis` (`accrual` by default, or `cash`) picks which basis leads the overview's Revenue charts.

- `payments` counts settled sales and reversals by `payment_kind`, a refund also by `refund_reason`; `refund_rate` and `chargeback_rate` are refunds and chargebacks over sales in the same bucket, by `network` (`billing.card_network` of the card brand) among others.
- `vamp_ratio` and `ecm_ratio` are the monitor's own ratios over `network_activity_daily`: Visa chargebacks and fraud reports over Visa sales in the bucket, and Mastercard chargebacks over Mastercard sales a month earlier (`network_prior`); use grain month. Their thresholds are the programs' levels (`disputerules.ProgramLines`).
- `disputes` counts dispute cases by when they became chargebacks, else opened, by `dispute_kind` (inquiry, chargeback, prevented, unknown), `dispute_reason`, `outcome` (open, won, lost, closed, unreported), `network` and `kind` (the disputed charge: initial or renewal); `dispute_win_rate` is won over won and lost. `fraud_reports` counts issuer fraud reports by `outcome`: what OpenRails did. A program's standing, which divides by the month's sales or the month before's, is the `programs` widget's (`GET /v1/metrics/dispute-programs`), not a measure.
- `purchases` and `rebills` take their outcome as of the range end: a purchase quiet for an hour without an approval has failed, a renewal past its 15-day dunning window uncollected after a failed try or a recorded miss is lost. A renewal its provider collects with no attempt or miss recorded is `unobserved`: nothing says how it ended, and no rate counts it. `rebill_rate` is collected over closed renewals; `dunning_recovery_rate` is recovered over closed renewals whose first try failed or was missed. A renewal's attempts include those a host book reported (`reported_attempts`: outcome and time, no amount, card or code) until its provider's record replaces them; `evidence` is `host_reported` on a renewal that holds one, else `provider`. A reported attempt never reaches `cash`, `payments` or the ledger, and the `attempts` measures count only what a PSP answered.
- `attempts` count authorizations by `outcome` (approved, declined by the issuer, refused by the merchant or its gateway, error) and `decline_cause` (customer, issuer, fraud, merchant, processing, unknown); the decline mix is `attempts` declined by `decline_cause`. `authorization_rate` is approved over approved and declined, `issuer_discretion_decline_rate` declines caused by the issuer or fraud over the same; refusals and errors are in neither. `first_try_rebill_approval_rate` is renewals whose first attempt was approved over renewals with a first attempt; a missed renewal is in neither. Attempts and rebills split by card (`card_brand`, `card_bin`, `token_type`) and by `network_transaction_id` (sent, missing, none), attempts also by `visa_category`, `advice_code` and `network_advice_code`.
- `usage_charged` is priced usage by `charge`: charged, or forgiven by the customer's grace.
- `checkouts` counts checkouts (invoices OpenRails started for a customer to pay, with a total) by creation, with the `step` they reached and their `outcome` as of the range end ([invoices](invoices.md)); `checkout_value` sums their totals. `checkout_conversion_rate` is paid over settled checkouts whose payment form loaded (Stripe Checkout's completed over loaded); `checkout_submission_rate` the share of those whose customer asked to pay, so one less it is opened and left; `customer_conversion_rate` counts customers instead, whatever they retried. `sales` and `sales_customers` count paid checkouts by payment, `repeat_purchase_rate` the customers whose sale was not their first (`purchase_number`). Their dimensions are the checkout's facts: `customer_type` (new, returning, reactivated), `country` and `country_source`, `language`, `attribution_source`, `attribution_medium`, `attribution_campaign`, `attribution_referrer`, `attribution_affiliate`, `purchase_number`, `origin` and `surface`; `cash` and `payments` take the facts of the checkout behind each payment, a renewal's being the checkout that bought its subscription, except `customer_type`, which only a checkout's own payment carries.

## Ops view

The `ops` group is operator signals, queryable but off the health overview, each with a finding at its threshold: `open_findings` (by `finding_group`: orphaned, freeloader, duplicate_coverage, other), `verification_pressure`, `verification_pressure_age_seconds`, `webhook_silence_age_seconds`, `webhook_rejects`, `webhook_drift_events` and `entitled_customers`. The console's Ops › Signals page lays them out with missed renewals by `miss_reason`, and Ops › Findings counts open findings by group.

## Health overview

`DefaultWidgets(profile)` leads a subscription business with its owner's tiles, in order: Expected renewal revenue for the next 30 days (a `forecast` two tiles wide: one query of `expected_renewal_revenue`, `mrr`, `cmrr`, `renewals_due` and both expected rates), MRR, Members now (`members` today), New customers and Reactivated customers in the last 24 hours (`subscriber_movements` by `movement` new or reactivation, `recorded` live: what an import brought never counts), Voluntary and Involuntary churn over 30 days (`subscriber_churn_rate` by its `churn_type`), Net revenue retention, At-risk MRR (`mrr_at_risk`, dunning and `card_expiring`), and Members at risk; Unconfirmed MRR (`unconfirmed_mrr`) is a widget a merchant adds, not a default. Then sections, each a `heading`, its tiles and its charts, for what the profile has data for. Members, for subscriptions: Members by state (a `breakdown` of `members` by `member_state`, summing to Members now), today's states as a donut and the states over the page's range stacked. Revenue: MRR over the page's range across the page, recognised revenue against cash by month for the last 12, recognised revenue by account and deferred revenue, cash by kind and by PSP (the basis's first), and for subscriptions MRR movements by month, scheduled churn and contraction for the next 12 weeks and at-risk MRR by reason. Retention: the cohort heatmap, net and gross revenue retention and the rebill rate by month. Payment health: First-try rebill approval, and for card payments Authorization rate, Issuer-discretion decline rate, Visa chargeback ratio (`vamp_ratio`, with its program levels) and Refund rate, then renewals by outcome, dunning and at-risk recovery, and for card payments the authorization, dispute and fraud charts. Checkout and customers: Checkout conversion, the funnel, customers by type, the repeat purchase rate, and sales and cash by country and by source. Credits and usage: Usage charged, Active customers and Outstanding credit (`balance`, `customer_units`) with their charts. An empty merchant gets the tiles of a subscription business and no charts; the console reads them as "—" and points to catalog and PSP setup.

The widget kinds are general, so adding a tile or chart is adding a widget to `DefaultWidgets`:

- `kpi`: the value over the range (a snapshot at its end), its change against the comparison, coloured by the measure's `direction`, a ratio's in points, and a sparkline: the console runs the same query by `time` at grain `auto`. A measure with thresholds names the level reached or the first ahead among those in force at the range's end, by its direction (its tooltip says so); a program's ratio (`program` in the schema) takes its level from the dispute monitor (`GET /v1/metrics/dispute-programs`) for the month the range ends in, which applies the minimum counts the ratio alone does not, and colours its value by it.
- `forecast`: its first measure's figure over the widget's own range, then the money it is reached from, the query's other money measures in order as short-labelled numbers; no time grouping. Its rates, with the months they read, are only in the figure's tooltip. The overview's reads MRR, Committed MRR and Due, each from the one result; an unknown figure reads "—".
- `breakdown`: one count's total, then its count at each value of one dimension of closed values in their order, those with none left out; no time grouping. The overview's is the members by state, which add up to it.
- A widget all of whose measures take `psp`, and whose own query neither groups nor filters by it, carries a PSP picker (All, then each PSP by key) that narrows that widget alone. The choice is the page view's, kept in the URL (`psp.<widget id>`), never the saved layout. The rates that take it include `rebill_rate`, `first_try_rebill_approval_rate`, `dunning_recovery_rate`, `authorization_rate`, `issuer_discretion_decline_rate`, `refund_rate`, `chargeback_rate`, `vamp_ratio`, `ecm_ratio` and `subscriber_churn_rate`; the MRR, retention and forecast measures do not.
- A `kpi` of `subscriber_churn_rate` filtered to some `churn_type`s carries short-labelled numbers: the same measure by `churn_type`, the churn neither voluntary nor involuntary (Unknown cause, Chargebacks) when it is not zero.
- Each tile carries an info icon by its title (hover, focus or tap): what its number is, its window, what it assumes (the forecast's rates with their months) and why a value it cannot know reads "—". Unknown never reads as zero. A tile of a day or less draws its sparkline over the last 30 days by day.
- `heading`: a section title; its query is empty, which validation requires (`widget_has_query`).
- `programs`: each card PSP's standing in each dispute monitoring program for the month the page's range ends in: the ratio so far, projected, and its level; its query is empty too. Card payments' Payment health section carries it beside the VAMP and ECM ratios, each shaded in bands at its program's levels, the chargeback rate, the refund rate, disputes by reason and by the disputed charge's kind, the dispute win rate and fraud reports by outcome.
- `bar` and `area` stack a measure's series split by a dimension, signed values apart (`stackOffset` sign), so refunds stack below the axis and declines by cause make a mix. A bar chart whose series go both ways draws their net as a line (net new MRR over its movements, net cash).
- `line` draws each of its measures' `thresholds` in force at each bucket's middle (`from`, `until` are instants, so a month in any timezone reads its own month's levels) as a stepped line; one measure alone shades the band from each level towards worse.
- `cohort`: a heatmap of `cohort_retention` by `cohort` and `months_since_start`, a row per cohort, each cell the share retained; validation requires those two dimensions.
- `funnel`: one count measure by one dimension whose values are ordered steps, with no time (`funnel_shape` otherwise); each bar is the rows that reached its step or went further, with its share of the step before.
- The page's currency switch lists the currencies with cash, usage, credits sold or credit held in the range, defaults to the one with the most cash in major units, hides with one, and filters every widget all of whose measures allow `currency`. Money never sums across currencies. Tiles and charts show fiat money to the cent and a merchant's own unit at its scale with its name, read from the merchant's declared currencies (staff who may read the configuration; others see the unit's code).
- The page's comparison (`previous_period` or `previous_year`) applies to every widget that compares.

## How it works

**Query.**

1. `DecodeQuery` decodes the body strictly: an unknown key is `unknown_body_key` with a did-you-mean.
2. `ValidateAt(q, now)` checks measures, dimensions, grain (`Grains`), range, filters, order, limit and compare, and returns every error at once (`ValidationError` of `FieldError{code, param, message, did_you_mean, valid}`). A filter value is checked against each requested measure's own values. The handler answers `400 metrics_query_invalid` with them in `metadata.errors`. A relative range ends today on the deployment's clock; `auto` resolves to a grain from the range. A time series is capped at `MaxBuckets` (400), a result at `MaxLimit` (1,000) rows. A money measure without a single-currency filter adds `currency` as an implicit group-by.
3. `compile` groups the plan's leaf measures by family and builds one statement per family kind: `compileFlow` (rows whose time column is in the range, bucketed by `date_trunc`), `compileSnapshot` (state at each bucket edge, from `unnest($n::timestamptz[])`), the MRR kinds (`mrr.go`: snapshots of the facts before each edge, the opening base, the trailing windows, what is scheduled and at-risk MRR), `compileCohort` (each cohort month's movements through each month since), `compileLedgerBalance` (an account's total less its flows from each edge) and `compileDepletion` (prepaid balances against their trailing 7-day usage). Every SQL fragment comes from `families` and `Measures`; the merchant id, grain, bounds and filter values are bind arguments, and a filter is `expr = ANY($n)`. A slice's values are registry constants, inlined as checked literals.
4. `Service.run` executes the statements in one `MerchantTx`. `toLeaf` reads each aggregate exactly (bigint as `int64`, float8 for durations); groups are folded, time series zero-filled, ratios and differences computed with `big.Rat`, then rows ordered and limited. A money cell is a `MoneyCell`, encoded as a decimal string; a money ratio rounds half away from zero to whole native units (`moneyCellFromRat`), and a value outside `int64` is an error.
5. Every result reports each PSP's known-through (`freshness`, `reconcile.KnownThroughs`, [payment providers](payment-providers.md#staying-in-sync)), never cached (`knownAt`). A figure or a series point summing several PSPs is known only through the earliest known-through of the stale PSPs holding records in the range (a subscription live in it or a payment in it, `heldSQL`) that it sums: under the `psp` and `rail` filters, and its row's own `psp` or `rail`. A time bucket starting at or after it reads null for every measure of what PSPs report (`fromPSPs`: not usage, limits, findings, webhook health, scheduled MRR, runoff, cohorts, checkouts, members or unconfirmed MRR): unknown, never zero nor carried forward. A figure with no time is its last known value: read at that instant (`cutAt`, its snapshots as of it; a range starting after it keeps only its snapshots), each row at its own PSPs' (`lastKnown`). `known_through` is the earliest such instant before the range's end, the figure's as-of. A stale PSP with no known-through leaves what it sums unknown throughout. A rebill cycle due after its stale PSP's known-through is in no rebill measure (`pastKnownThrough`). What awaits a provider is each PSP's `awaiting`, never at-risk MRR.
6. `Schema()` renders the registry for `GET /v1/metrics/schema`: measures with formulas, groups, directions, thresholds, dimensions and their values, grains, examples, `Caveats`, `Deferred` names and the limits.

The engine owns no table and runs no job. It reads `payments`, `invoice_lines`,
`prices`, `subscriptions`, `subscription_cancellations`, `subscription_mrr`, `mrr_movements`, `mrr_movement_lines`, `mrr_risk_cases`, `mrr_risk_episodes`, `scheduled_changes`, `money_settings`, `payment_methods`, `customer_delinquency`, `credit_grants`,
`limit_windows`, `product_access`, `product_entitlements`,
`ledger_transfers`, `ledger_accounts`, `ledger_daily`, `ledger_type_totals`, `revenue_schedules`, `webhook_health`, `webhook_health_daily`,
`psps`, `custodians`, `payment_attempts`, `payment_method_versions`,
`provider_intents`, `rebill_cycles`, `subscription_status_transitions`, `psp_freshness`,
`reconciliation_findings`, `disputes`, `fraud_reports` and `network_activity_daily`; the usage families read the event store's usage history, priced as usage reports price it (`metrics.Service.runUsage`), and `scheduled_revenue` runs the live schedules forward in Go (`metrics.Service.runRunoff`). A measure sees only what those tables still retain:
payment attempts, status transitions and rebill cycles 25 months;
usage history for good (by UTC quarter hour); webhook health days 13 months; resolved
findings 12 months.

**Adding a measure.** Declare it in `declared` (`registry.go`) with its family, `Expr` or `Agg`, dimensions, group and direction. A new outcome of an existing fact is a dimension value with its expression in the family's `DimExprs` and values in `DimValues`, and its rate a ratio over slices, not a new count. Removing or renaming a measure ships a migration that drops saved widgets naming it.

**Dashboard read.** `dashboard.Service.Get` reads `GetDashboardConfig` for the context's merchant. The console saves a layout only when someone changes it (a drag, a resize, an edit); a migration that changes the overview brings a saved layout nobody customised (no widget added, the tiles it replaces unedited) to the new default and leaves any other as saved. With no row it runs `GetDashboardProfile` and answers `DefaultWidgets(profile)` with the profile. Nothing is written until the merchant saves. A stored layout is decoded as saved; a row that does not decode is an error. Stored widgets are not validated again on read: the migration that retires a measure or dimension drops the widgets naming it, deleting a layout it leaves empty.

**Dashboard save.** `PUT /v1/merchant/dashboard` replaces the whole layout:

1. `DecodePut` decodes `{"widgets": [...]}` strictly: an unknown key anywhere,
   widget queries included, is `unknown_body_key`.
2. `ValidateWidgets` returns every error at once, each named by its widget (`widgets[i].<field>`): at most `MaxWidgets` (80); an `id` present and unique; a `title`; a `viz` from `VizTypes`; `x, y >= 0` and `w, h >= 1`; a heading's or programs widget's query empty (`widget_has_query`); and each other query through `metrics.ValidateAt`, its errors re-parameterized `widgets[i].query.<param>`. A failure is `400 dashboard_invalid` with the errors in `metadata.errors`.
3. The handler requires a bound staff identity (`authentication_required`
   otherwise); `UpsertDashboardConfig` stores the layout with `updated_at` and
   `updated_by` (the staff subject; `host` for an in-process call).

There is no revision check: the last save wins. Validation uses the wall clock
(`time.Now`); only relative-range bucket counts depend on it.

**Draw.** The console's dashboard page (`web/billing-ui/src/admin/pages/dashboard`) reads `GET /v1/metrics/schema` once (`registry.ts`) for directions, thresholds and dimensions, runs each widget's query through `POST /v1/metrics/query` under the page's range, currency and comparison (`widgetQuery`), and adds and edits widgets (`widget-editor.tsx`) before a save. One note beside the range picker names each PSP whose data is behind or missing and, opened, its known-through, cause, fix and what awaits it (`freshness-note.tsx`). Any range may be picked. Charts hatch the buckets from `known_through` and draw missing values as gaps; a figure 24 hours or more past its `known_through` reads "As of" that date. The editor and the Reports page's explorer build queries from the schema (`query-builder.tsx`), so every measure can be charted by its dimensions without console changes.

**Restore.** A merchant archive carries the MRR facts; nothing is derived from them to prove.

**Storage.** One table, `dashboard_configs`: `merchant_id` (primary key),
`layout jsonb`, `updated_at`, `updated_by`.

## Interfaces

- Go: `Client.QueryMetrics(ctx, billing.QueryMetricsParams)`, `Client.GetMetricsSchema`, `Client.GetDashboard(ctx)` and `Client.SetDashboard(ctx, billing.SetDashboardParams)`; types `billing.QueryMetricsParams`, `MetricsRange`, `MetricsOrder`, `MetricsResult`, `MetricsColumn`, `MetricsSchema`, `Dashboard`, `DashboardWidget`, `DashboardGrid`, `SetDashboardParams`.
- HTTP: `POST /v1/metrics/query`, `GET /v1/metrics/schema` and
  `GET /v1/metrics/dashboard`, in the `Metrics` route group (`merchant:metrics:read`
  or `root:metrics:read`), mounted only when the host turns on
  `RouteGroups.Metrics`; `PUT /v1/merchant/dashboard` (`MerchantConfig` group,
  update level, `merchant:config:manage`).
- Errors: `metrics_query_invalid`, `dashboard_invalid`, `service_unavailable`,
  `authentication_required`.
- Guides: [metrics for LLMs](../client.md#metrics),
  [billing administration](../../web/billing-ui/README.md#staff-administration).

## Guarantees

### 1. Exactly-once provider calls
Does not apply: reporting reads local tables and calls no provider.

### 2. Agreement with providers
Does not apply: it reports what OpenRails recorded and stores presentation; the systems that write those rows keep them in agreement.

### 3. Exact money
Money leaves are SQL integer sums cast to `bigint`, carried as `int64` and written
as decimal strings. Money never sums across currencies: `currency` becomes a
group-by unless one currency is filtered. Ratios divide exact rationals and round
once. A dashboard layout holds queries, not amounts.

Checks:
- Every money measure that is not a ratio or difference casts its `Expr` to `::bigint`.
- `ValidateAt` sets `ImplicitCurrency` when a money measure has no single-currency filter.
- `leaf.add` and `moneyCellFromRat` refuse a value outside `int64`.
- A `currency` filter is normalized by `money.NormalizeCurrency` before binding.

### 4. Access control and tenant isolation
Over HTTP the metrics routes check `needMetrics`; saving a dashboard needs the
merchant-config manage permission. The in-process `Client` checks no permission,
as everywhere. The merchant comes from the credential or handle
(`merchant.Require`), never the query or body. Every metrics statement's first
predicate binds the merchant id to the family's `merchantCols` column, its joins
match `merchant_id`, and all run in one `MerchantTx`; every dashboard read and
write names the context's merchant, the table's key. Results are aggregates; the
`customer` dimension groups by customer UUID and returns nothing else about the
customer.

Checks:
- `merchantCols` names a column for every family but `FamDepletion`, whose SQL binds `$1` in both subqueries.
- Every `DimJoins` and `From` join in `registry.go` joins on `merchant_id`.
- `GET /v1/metrics/dashboard` is in the `Metrics` group and `PUT /v1/merchant/dashboard` in `MerchantConfig` at `LevelUpdate` (`internal/http/routes/ops.go`).
- `Service.Get` and `Service.Put` take the merchant from `merchant.Require`, never the body.
- `GetDashboardConfig`, `UpsertDashboardConfig` and `GetDashboardProfile` all bind `merchant_id`.
- OR-J01-S02 refuses the metrics and dashboard routes without a valid credential.

### 5. Contracts match the code
`QueryMetrics`, `GetMetricsSchema`, `GetDashboard` and `SetDashboard` are in
`api/go.txt` for `*Client`; their routes are declared once in
`internal/http/routes/ops.go`, and the in-process client calls the same handlers.
The vocabulary itself (measure and dimension names) is in no generated snapshot, yet a widget is a metrics query, so it is part of the dashboard's contract: a removed measure is refused, and its removal ships a migration that drops saved widgets naming it.

Checks:
- `api/openapi.json` and `wire.ts` carry `QueryMetricsParams`, `MetricsResult` and `MetricsSchema`; `wire.ts` carries `Dashboard`, `DashboardProfile`, `DashboardWidget` and `SetDashboardParams`.
- `Schema().Limits` reports `MaxBuckets` and `MaxLimit`, the same constants validation uses.
- `DecodePut` decodes into `billing.DashboardWidget` with unknown fields refused, like the metrics API.
- `registry` panics at start on a measure without a direction, a slice of a measure without `Agg`, or a slice value outside its dimension's values.
- Compare the console's hand-written `Dashboard` and `Widget` (`web/billing-ui/src/admin/lib/api/metrics.ts`) with `wire.ts`: `updated_at` and `updated_by` are optional there but `string | null` on the wire.

### 6. Data lifecycle
The engine owns no table. Every flow statement bounds its time column by the range.
`dashboard_configs` has retention class state; a row lives as long as its
merchant. Merchant archives exclude it as presentation, so a restored merchant
starts from the default template.

Checks:
- `compileFlow` adds `TimeExpr >= from` and `TimeExpr < to` to every flow statement.
- `internal/retention/tables.go` classes `dashboard_configs` as `State`.
- `merchantarchive`'s `excludedTables` lists `dashboard_configs`.

### 7. Work scales with activity
Does not apply: reporting runs no background work; a query runs at request time, capped at 400 buckets and 1,000 rows.

### 8. Abuse protection
Does not apply: staff and application routes only, with no public or customer entry point; OpenRails rate-limits no metrics route, and a layout is capped at 80 widgets.

### 9. Destructive-action safeguards
Does not apply: the engine is read-only, and the dashboard's only write replaces presentation; it is stamped with `updated_by` and undone by another save.

## Tests

- OR-J53-S01 buys a membership and four invoices on one merchant (a refund, a chargeback and its won dispute, a decline recovered by another card, a decline left) and checks `cash`, `payments`, `attempts`, `purchases` and `rebills` by kind and outcome, and their rates, against the measures they replace; a measure and a dimension the registry does not serve are refused.
- OR-J53-S10 follows a New York merchant's membership (charged back, the dispute won), monthly plan and lifetime purchase (partly refunded) through June and New York's 1 July: `recognized_revenue` by month and account equals the general ledger's transfers grouped by New York months (the plan's June recognition dated there), `cash` by kind equals the payments and Stripe's fees, `balance` at each month's start equals the transfers before it, and `scheduled_revenue` read on 20 June equals what the recognition job then posts.
- OR-J53-S11 checks credit bought, spent and lapsed (`credits_sold`, usage revenue and breakage by transfer type, credit held at the pack's rate until it lapses, `cash` funding `usage_revenue`) and usage owed beyond the balance (usage revenue as it accrues, `usage_receivable` until remitted, then cash) against the books.
- OR-J53-S12 checks that `accounting.basis` `cash` leads the revenue charts with cash collected and the accrual default with recognised revenue, with no revenue tile, both bases answering, and that a `balance` read across accounts is `dimension_required`.
- OR-J40-S50 plans every books measure by each of its dimensions, by time and not, in two zones, with no sequential scan of `payments`, `revenue_schedules` or the rollups and no read of `ledger_transfers`, and reads a past month and a past balance the same after later postings.
- OR-J53-S02 checks the overview a subscription and card merchant gets, that every widget answers under each currency of the switch with only that currency's cash, that an empty merchant's tiles answer, that every profile's overview saves, that a removed measure cannot be saved, and that the dashboard migrations drop saved widgets naming one.
- OR-J53-S03 checks that every money measure splits by currency unless one is named, by PSP and over time too, and that money beside a measure without currency is refused.
- OR-J53-S04 sells and meters usage at 23:30 in a merchant keeping its books in Honolulu and checks that both count on that local day: the date range and day buckets start at Honolulu's midnights and the result names the zone.
- OR-J53-S05 sells at 01:30 in Santiago on the day its clocks moved from midnight to 01:00 and checks a day chart across it: one row per date, the changed day from the transition, the sale on it; and that the catalogue marks the measures read from rollups kept per UTC date.
- OR-J46-S12 checks the dispute measures against their records (disputes by kind, reason, outcome and charge kind, the win rate, the chargeback rate by network and its lines, fraud reports, refunds by reason) and that a card merchant's overview carries the `programs` widget.
- OR-J53-S06 follows two customers over four months (new, a second currency, expansion, contraction, churn by chargeback and by the merchant, churn outside the opening base, reactivation, a cancel at period end and its resume) and checks the movements by month against the movements recorded, MRR, subscribers, ARPA, LTV, subscriber churn by type, NRR and GRR as each month began, churn read monthly by day and over 90 days, LTV over the trailing three months, the cohort's retention by subscribers and MRR, MRR by product at a past date, distinct subscribers, scheduled churn, cancellations by month, type and reversal, and the overview's tiles.
- OR-J53-S07 checks that a card merchant's chargeback ratio tile and the VAMP and ECM charts carry the programs' levels from `disputerules.ProgramLines` with the months each is in force, and that one chargeback under VAMP's minimum count reaches no level whatever its ratio.
- OR-J53-S13 reads `cmrr` at instants an hour apart as two customers cancel at period end, a downgrade is scheduled and one cancel is resumed: each reading is what was committed then, by currency too.
- OR-J53-S14 builds three months of history before a range (a voluntary cancel, three paid renewals, one lost) and checks `renewals_due`, both expected rates with their `period`, `expected_renewal_revenue` to the unit, `cmrr` leaving out a pending cancel, and the overview's forecast tile reading the same.
- OR-J53-S17 records two CCBill renewals as an earlier release left them (no attempt, no miss) and checks they are `unobserved`, in no rate, and so in the renewals list; OR-J53-S18 checks that a forecast whose only renewal history they are is null while what is due is known.
- OR-J53-S19 imports cancels at period end, one decided days ago and one undated, beside an ended undated one, and checks `cmrr` and `cancellations` at instants around them and after their end.
- OR-J53-S20 checks that a subscription past due with an expiring card counts once in the overview's at-risk tile and under each reason apart; OR-J53-S21 that an imported paid-through no sale covers is `unconfirmed_mrr`, no risk, and an unconfirmed member.
- OR-J53-S22 follows six customers through a weekly plan (new, canceling, an expiring card, renewed, declined, returning on another plan, comped) and checks `members` by state now and on a past morning, that the states add up, and the overview's Revenue and Members sections.
- OR-J53-S16 imports five customers on NMI and CCBill and checks voluntary churn by PSP (subscriptions, a move between PSPs in one movement churn on neither), under a PSP filter and by month, against the overall rate of customers.
- OR-J42-S30 runs every MRR measure by itself, by each of its dimensions, by two, and filtered by currency and by product, over time and not, ending now and in the past, in UTC and New York, with sequential and bitmap scans off (`metrics.Statements`): no relation is scanned whole, every scan's index condition names the merchant, and each movement, line, case and episode read is an index-only scan bounded by its instant that runs once (a read whose bound selects every row, such as an MRR snapshot's, may take a covering index of another order with the bound as its filter).
- OR-J42-S32 settles MRR leaving a product, a currency and a customer (at once, and at a period's end with nothing run), each product's MRR and the distinct customers falling to none.
- OR-J42-S33 ends a counted customer's subscription with a full refund that revokes access: the refund and its replay finalize, and the distinct customers fall once.
- OR-J14-S70 (`rebills` missed), OR-J17-S01 (`mrr`, `scheduled_mrr`), OR-J23-S16 (`limits_reached`) and OR-J42-S11 to S15 (`mrr_at_risk`, `at_risk_recovery_rate`) query through the Go client over real PostgreSQL.
- OR-J38-S85 shows credits sold in the merchant's own units at each unit's scale with its name.
- OR-J38-S41 draws the health overview in the console (its sections, the forecast's headline and short-labelled money with the rates in its tooltip, the members tile, the cohort heatmap, the cash donut and the attempts table naming the PSP by key, tile labels that fit), which reads `GET /v1/metrics/dashboard`.
- OR-J38-S34 counts `POST /v1/metrics/query` as a read when proving a configuration reader writes nothing.
- OR-J01-S02 probes the metrics and dashboard routes without a credential.
- `internal/modules/metrics` and `internal/modules/dashboard` check the registry, removed names, `auto` grain and every profile's layout without a database.
- Gaps: no test covers money ratios, the snapshot, balance and depletion families beyond currency splits, or one merchant's query against another's rows. No statement timeout bounds a slow query; only request cancellation stops it.
