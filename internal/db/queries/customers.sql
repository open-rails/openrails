-- A payable identity is (merchant_id, issuer, id) (OIDC Core §5.7): id is the
-- issuer's stable UUID subject, issuer NULL for the host's own users. The same
-- person can have independent billing relationships with merchants.

-- name: CreateCustomer :many
-- A customer's first authenticated request makes its row with the issuer of
-- its subject (NULL: the host's own users). An existing row is unchanged.
INSERT INTO billing.customers (id, merchant_id, issuer)
VALUES (sqlc.arg(id), sqlc.arg(merchant_id), sqlc.narg(issuer))
ON CONFLICT (merchant_id, id) DO NOTHING
RETURNING id, created_at;

-- name: RecordCustomerSignIn :exec
-- The customer's first sign-in here with its own credential; a later one
-- writes nothing.
UPDATE billing.customers SET signed_in_at = now()
WHERE merchant_id = sqlc.arg(merchant_id) AND id = sqlc.arg(id) AND signed_in_at IS NULL;

-- name: EnsureCustomerRow :many
-- FK-target materialization before commerce writes. The scoped primary key
-- resolves concurrent first touches without a read or cross-merchant claim.
INSERT INTO billing.customers (id, merchant_id)
VALUES (sqlc.arg(id), sqlc.arg(merchant_id))
ON CONFLICT (merchant_id, id) DO NOTHING
RETURNING id, created_at;

-- name: EnsureCustomerRows :many
-- EnsureCustomerRow for many customers, in id order.
INSERT INTO billing.customers (id, merchant_id)
SELECT c.id, sqlc.arg(merchant_id)::uuid FROM unnest(sqlc.arg(ids)::uuid[]) AS c(id)
ORDER BY c.id
ON CONFLICT (merchant_id, id) DO NOTHING
RETURNING id, created_at;

-- name: GetCustomer :one
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id) AND id = sqlc.arg(id);

-- name: SetCustomerKey :exec
-- The merchant's own key for the customer; NULL clears it. A key another
-- customer of the merchant holds violates customers_key_key.
UPDATE billing.customers SET key = sqlc.narg(key)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
  AND key IS DISTINCT FROM sqlc.narg(key)::text;

-- name: UpdateCustomerTaxDetails :exec
-- Updates customer tax jurisdiction, tax ID, and exemption posture; each
-- field is only changed when its set_* flag is true.
UPDATE billing.customers
SET tax_address = CASE WHEN sqlc.arg(set_tax_address)::boolean THEN sqlc.narg(tax_address)::jsonb ELSE tax_address END,
    tax_id_type = CASE WHEN sqlc.arg(set_tax_id)::boolean THEN sqlc.narg(tax_id_type)::text ELSE tax_id_type END,
    tax_id_value = CASE WHEN sqlc.arg(set_tax_id)::boolean THEN sqlc.narg(tax_id_value)::text ELSE tax_id_value END,
    tax_exempt = CASE WHEN sqlc.arg(set_tax_exempt)::boolean THEN sqlc.arg(tax_exempt)::text ELSE tax_exempt END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: ListCustomerIDsByKey :many
-- The customers of the merchant holding keys; a key none holds is absent.
SELECT c.key::text AS key, c.id FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.key = ANY(sqlc.arg(keys)::text[]);

-- name: ListCustomersByIDs :many
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY created_at DESC, id DESC;

-- name: ListCustomersByIDRange :many
-- The customers whose id lies in [lo, hi], newest first: those whose id
-- begins with a searched prefix, read on the primary key.
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id BETWEEN sqlc.arg(lo)::uuid AND sqlc.arg(hi)::uuid
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int OFFSET sqlc.arg(row_offset)::int;

-- name: ListMemberCustomerIDs :many
-- The customers among ids holding access at at: a live window of a product
-- (a subscription period or its renewal grace, a grant or a purchase).
SELECT c.id::uuid AS id FROM unnest(sqlc.arg(ids)::uuid[]) AS c(id)
WHERE EXISTS (
  SELECT 1 FROM billing.product_access pa
  WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = c.id
    AND pa.starts_at <= sqlc.arg(at)::timestamptz AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
    AND (pa.revoked_at IS NULL OR pa.revoked_at > sqlc.arg(at)::timestamptz) AND pa.deleted_at IS NULL
) OR EXISTS (
  SELECT 1
  FROM billing.subscription_items si
  JOIN billing.subscriptions s
    ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
   AND s.deleted_at IS NULL
   AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at)::timestamptz))
  LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
  LEFT JOIN LATERAL (
      SELECT COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
      FROM billing.import_records ir
      WHERE s.collection_policy <> 'engine'
        AND (s.current_period_ends_at IS NULL OR s.current_period_starts_at IS NULL OR s.status = 'ended')
        AND ir.merchant_id = s.merchant_id AND ir.kind = 'subscription' AND ir.object_id = s.id
  ) book ON true
  CROSS JOIN LATERAL (
      SELECT
          CASE WHEN s.status = 'ended' AND book.as_of IS NOT NULL
               THEN GREATEST(book.as_of, s.started_at)
               ELSE billing.derive_sub_item_window_start(
              s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
              si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
              s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
              pr.billing_interval_months, pr.billing_interval_hours, book.as_of, sqlc.arg(at)::timestamptz
               ) END AS w_start,
          billing.derive_sub_item_window_end(
              s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
              s.end_reason, s.ended_at, s.provider_read_at,
              si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
              s.calendar_anchor_at, si.is_primary,
              s.current_period_starts_at, s.current_period_ends_at,
              pr.billing_interval_months, pr.billing_interval_hours, book.as_of,
              CASE WHEN s.collection_policy <> 'engine' AND s.current_period_ends_at IS NULL AND book.as_of IS NOT NULL THEN
                  (NOT EXISTS (SELECT 1 FROM billing.product_access bh
                               WHERE bh.merchant_id = s.merchant_id AND bh.source_type = 'book_history'
                                 AND bh.source_id = s.id::text AND bh.deleted_at IS NULL)
                   OR EXISTS (SELECT 1 FROM billing.product_access bh
                              WHERE bh.merchant_id = s.merchant_id AND bh.source_type = 'book_history'
                                AND bh.source_id = s.id::text AND bh.deleted_at IS NULL AND bh.revoked_at IS NULL
                                AND (bh.ends_at IS NULL OR bh.ends_at >= LEAST(book.as_of, sqlc.arg(at)::timestamptz))))
              ELSE true END,
              (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
                  SELECT 1 FROM billing.actions a
                  WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                    AND a.intent_type = 'subscription_collection'
                    AND a.status IN ('in_flight', 'unknown_needs_verify')
                    AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
              )),
              COALESCE((
                  SELECT EXISTS (
                      SELECT 1 FROM billing.payments rp
                      WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                        AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                        AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at)::timestamptz
                  )
                  FROM billing.invoices o
                  JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
                  WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
                    AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                    AND COALESCE(o.subscription_id, l.subscription_id) = s.id
                  ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
                  LIMIT 1
              ), false),
              sqlc.arg(suspend_during_dunning)::boolean,
              sqlc.arg(suspend_when_held)::boolean,
              sqlc.arg(at)::timestamptz
          ) AS w_end
  ) raw
  CROSS JOIN LATERAL (
      SELECT raw.w_start,
             CASE WHEN raw.w_end IS NOT NULL THEN LEAST(raw.w_end, s.grace_cutoff_at) END AS w_end
  ) d
  WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = c.id
    AND si.removed_at IS NULL
    AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
    AND d.w_start <= sqlc.arg(at)::timestamptz AND d.w_end > sqlc.arg(at)::timestamptz AND d.w_start < d.w_end
) OR EXISTS (
  SELECT 1
  FROM billing.invoice_lines l
  JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
  JOIN billing.subscriptions s
    ON s.merchant_id = l.merchant_id AND s.id = COALESCE(o.subscription_id, l.subscription_id) AND s.deleted_at IS NULL
  LEFT JOIN billing.subscription_changes pt
    ON pt.merchant_id = o.merchant_id AND pt.subscription_id = s.id AND pt.kind = 'terms' AND pt.from_source = 'order:' || o.id::text
  CROSS JOIN LATERAL (SELECT COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) AS line_start) ls
  CROSS JOIN LATERAL (
      SELECT billing.derive_invoice_line_end(
          COALESCE(o.subscription_bill_kind, ''), ls.line_start, o.period_ends_at, l.service_ends_at,
          l.billing_interval_months, l.billing_interval_hours, l.access_duration_hours,
          l.provider_access_default, s.calendar_anchor_at, pt.from_due_at,
          CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END
      ) AS raw_end
  ) le
  CROSS JOIN LATERAL (
      SELECT LEAST(
          le.raw_end,
          COALESCE(l.service_ended_at, 'infinity'::timestamptz),
          CASE
              WHEN s.status = 'ended' AND s.end_reason = 'chargeback'
                  THEN COALESCE(s.canceled_at, s.ended_at, 'infinity'::timestamptz)
              WHEN s.status = 'ended' AND s.ended_at IS NOT NULL
                   AND s.end_reason IS DISTINCT FROM 'upgrade'
                   AND NOT (s.current_period_ends_at IS NOT NULL AND s.ended_at >= s.current_period_ends_at AND l.access_duration_hours IS NOT NULL AND l.access_duration_hours > 0)
                  THEN s.ended_at
              ELSE 'infinity'::timestamptz
          END
      ) AS eff_end
  ) ef
  WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = c.id
    AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
    AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
    AND NOT EXISTS (
        SELECT 1 FROM billing.payments rp
        WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
          AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
          AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at)::timestamptz
    )
    AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
    AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
             AND ls.line_start >= s.ended_at)
    AND ls.line_start <= sqlc.arg(at)::timestamptz AND ef.eff_end > sqlc.arg(at)::timestamptz AND ls.line_start < ef.eff_end
);

-- name: CountCustomersUpTo :one
-- The merchant's customers, counted no further than row_limit.
SELECT count(*) FROM (
  SELECT 1 FROM billing.customers WHERE merchant_id = sqlc.arg(merchant_id)::uuid LIMIT sqlc.arg(row_limit)::int
) c;

-- name: ListCustomers :many
-- Identified customers (signed in or with a recorded contact) first, then
-- newest first. Keyset pagination derives the cursor's rank from after_id so
-- pagination.TimeID stays valid without changing cursor shape.
SELECT c.* FROM billing.customers c
LEFT JOIN billing.customer_contacts cc
  ON cc.merchant_id = c.merchant_id AND cc.customer_id = c.id
LEFT JOIN billing.customers ac
  ON ac.merchant_id = c.merchant_id AND ac.id = sqlc.narg(after_id)::uuid
LEFT JOIN billing.customer_contacts acc
  ON acc.merchant_id = c.merchant_id AND acc.customer_id = sqlc.narg(after_id)::uuid
WHERE c.merchant_id = sqlc.arg(merchant_id)
  AND (
    sqlc.narg(after_at)::timestamptz IS NULL
    OR (
      (c.signed_in_at IS NOT NULL OR cc.email IS NOT NULL OR cc.user_name IS NOT NULL OR cc.display_name IS NOT NULL)
        = (ac.signed_in_at IS NOT NULL OR acc.email IS NOT NULL OR acc.user_name IS NOT NULL OR acc.display_name IS NOT NULL)
      AND (c.created_at, c.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid)
    )
    OR (
      NOT (c.signed_in_at IS NOT NULL OR cc.email IS NOT NULL OR cc.user_name IS NOT NULL OR cc.display_name IS NOT NULL)
      AND (ac.signed_in_at IS NOT NULL OR acc.email IS NOT NULL OR acc.user_name IS NOT NULL OR acc.display_name IS NOT NULL)
    )
  )
ORDER BY (c.signed_in_at IS NOT NULL OR cc.email IS NOT NULL OR cc.user_name IS NOT NULL OR cc.display_name IS NOT NULL) DESC,
         c.created_at DESC,
         c.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMemberCustomers :many
-- ListCustomers kept to the customers holding access at at, as
-- ListMemberCustomerIDs reads it.
WITH params AS (
    SELECT sqlc.arg(merchant_id)::uuid AS merchant_id,
           sqlc.narg(after_at)::timestamptz AS after_at,
           sqlc.narg(after_id)::uuid AS after_id,
           sqlc.arg(at)::timestamptz AS at,
           sqlc.arg(suspend_during_dunning)::boolean AS suspend_during_dunning,
           sqlc.arg(suspend_when_held)::boolean AS suspend_when_held
)
SELECT c.id, c.merchant_id, c.issuer, c.key, c.created_at, c.signed_in_at,
       c.invoice_net_terms_days, c.invoice_collection_method, c.invoice_po_number,
       c.invoice_tax, c.invoice_billing_contacts, c.invoice_memo, c.low_balance_amounts,
       c.default_payment_method_id, c.collection_revoked_at, c.usage_suspended_at,
       c.usage_suspension_reason, c.tax_address, c.tax_id_type, c.tax_id_value,
       c.tax_exempt, c.default_address_id, c.limits, c.erased_at
FROM params p
JOIN billing.customers c ON c.merchant_id = p.merchant_id
LEFT JOIN billing.customer_contacts cc
  ON cc.merchant_id = c.merchant_id AND cc.customer_id = c.id
LEFT JOIN billing.customers ac
  ON ac.merchant_id = c.merchant_id AND ac.id = p.after_id
LEFT JOIN billing.customer_contacts acc
  ON acc.merchant_id = c.merchant_id AND acc.customer_id = p.after_id
WHERE (
    p.after_at IS NULL
    OR (
      (c.signed_in_at IS NOT NULL OR cc.email IS NOT NULL OR cc.user_name IS NOT NULL OR cc.display_name IS NOT NULL)
        = (ac.signed_in_at IS NOT NULL OR acc.email IS NOT NULL OR acc.user_name IS NOT NULL OR acc.display_name IS NOT NULL)
      AND (c.created_at, c.id) < (p.after_at, p.after_id)
    )
    OR (
      NOT (c.signed_in_at IS NOT NULL OR cc.email IS NOT NULL OR cc.user_name IS NOT NULL OR cc.display_name IS NOT NULL)
      AND (ac.signed_in_at IS NOT NULL OR acc.email IS NOT NULL OR acc.user_name IS NOT NULL OR acc.display_name IS NOT NULL)
    )
  )
  AND (EXISTS (
    SELECT 1 FROM billing.product_access pa
    WHERE pa.merchant_id = c.merchant_id AND pa.customer_id = c.id
      AND pa.starts_at <= p.at AND (pa.ends_at IS NULL OR pa.ends_at > p.at)
      AND (pa.revoked_at IS NULL OR pa.revoked_at > p.at) AND pa.deleted_at IS NULL
  ) OR EXISTS (
    SELECT 1
    FROM billing.subscription_items si
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL
     AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > p.at))
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    LEFT JOIN LATERAL (
        SELECT COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
        FROM billing.import_records ir
        WHERE s.collection_policy <> 'engine'
          AND (s.current_period_ends_at IS NULL OR s.current_period_starts_at IS NULL OR s.status = 'ended')
          AND ir.merchant_id = s.merchant_id AND ir.kind = 'subscription' AND ir.object_id = s.id
    ) book ON true
    CROSS JOIN LATERAL (
        SELECT
            CASE WHEN s.status = 'ended' AND book.as_of IS NOT NULL
                 THEN GREATEST(book.as_of, s.started_at)
                 ELSE billing.derive_sub_item_window_start(
                s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
                si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
                pr.billing_interval_months, pr.billing_interval_hours, book.as_of, p.at
                 ) END AS w_start,
            billing.derive_sub_item_window_end(
                s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
                s.end_reason, s.ended_at, s.provider_read_at,
                si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                s.calendar_anchor_at, si.is_primary,
                s.current_period_starts_at, s.current_period_ends_at,
                pr.billing_interval_months, pr.billing_interval_hours, book.as_of,
                CASE WHEN s.collection_policy <> 'engine' AND s.current_period_ends_at IS NULL AND book.as_of IS NOT NULL THEN
                    (NOT EXISTS (SELECT 1 FROM billing.product_access bh
                                 WHERE bh.merchant_id = s.merchant_id AND bh.source_type = 'book_history'
                                   AND bh.source_id = s.id::text AND bh.deleted_at IS NULL)
                     OR EXISTS (SELECT 1 FROM billing.product_access bh
                                WHERE bh.merchant_id = s.merchant_id AND bh.source_type = 'book_history'
                                  AND bh.source_id = s.id::text AND bh.deleted_at IS NULL AND bh.revoked_at IS NULL
                                  AND (bh.ends_at IS NULL OR bh.ends_at >= LEAST(book.as_of, p.at))))
                ELSE true END,
                (s.collection_policy = 'engine' AND s.status = 'active' AND p.suspend_when_held AND EXISTS (
                    SELECT 1 FROM billing.actions a
                    WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                      AND a.intent_type = 'subscription_collection'
                      AND a.status IN ('in_flight', 'unknown_needs_verify')
                      AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
                )),
                COALESCE((
                    SELECT EXISTS (
                        SELECT 1 FROM billing.payments rp
                        WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                          AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                          AND rp.deleted_at IS NULL AND rp.access_revoked_at <= p.at
                    )
                    FROM billing.invoices o
                    JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
                    WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
                      AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                      AND COALESCE(o.subscription_id, l.subscription_id) = s.id
                    ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
                    LIMIT 1
                ), false),
                p.suspend_during_dunning,
                p.suspend_when_held,
                p.at
            ) AS w_end
    ) raw
    CROSS JOIN LATERAL (
        SELECT raw.w_start,
               CASE WHEN raw.w_end IS NOT NULL THEN LEAST(raw.w_end, s.grace_cutoff_at) END AS w_end
    ) d
    WHERE si.merchant_id = c.merchant_id AND si.customer_id = c.id
      AND si.removed_at IS NULL
      AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
      AND d.w_start <= p.at AND d.w_end > p.at AND d.w_start < d.w_end
  ) OR EXISTS (
    SELECT 1
    FROM billing.invoice_lines l
    JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
    JOIN billing.subscriptions s
      ON s.merchant_id = l.merchant_id AND s.id = COALESCE(o.subscription_id, l.subscription_id) AND s.deleted_at IS NULL
    LEFT JOIN billing.subscription_changes pt
      ON pt.merchant_id = o.merchant_id AND pt.subscription_id = s.id AND pt.kind = 'terms' AND pt.from_source = 'order:' || o.id::text
    CROSS JOIN LATERAL (SELECT COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) AS line_start) ls
    CROSS JOIN LATERAL (
        SELECT billing.derive_invoice_line_end(
            COALESCE(o.subscription_bill_kind, ''), ls.line_start, o.period_ends_at, l.service_ends_at,
            l.billing_interval_months, l.billing_interval_hours, l.access_duration_hours,
            l.provider_access_default, s.calendar_anchor_at, pt.from_due_at,
            CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END
        ) AS raw_end
    ) le
    CROSS JOIN LATERAL (
        SELECT LEAST(
            le.raw_end,
            COALESCE(l.service_ended_at, 'infinity'::timestamptz),
            CASE
                WHEN s.status = 'ended' AND s.end_reason = 'chargeback'
                    THEN COALESCE(s.canceled_at, s.ended_at, 'infinity'::timestamptz)
                WHEN s.status = 'ended' AND s.ended_at IS NOT NULL
                     AND s.end_reason IS DISTINCT FROM 'upgrade'
                     AND NOT (s.current_period_ends_at IS NOT NULL AND s.ended_at >= s.current_period_ends_at AND l.access_duration_hours IS NOT NULL AND l.access_duration_hours > 0)
                    THEN s.ended_at
                ELSE 'infinity'::timestamptz
            END
        ) AS eff_end
    ) ef
    WHERE l.merchant_id = c.merchant_id AND l.customer_id = c.id
      AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
      AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
      AND NOT EXISTS (
          SELECT 1 FROM billing.payments rp
          WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
            AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
            AND rp.deleted_at IS NULL AND rp.access_revoked_at <= p.at
      )
      AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
      AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
               AND ls.line_start >= s.ended_at)
      AND ls.line_start <= p.at AND ef.eff_end > p.at AND ls.line_start < ef.eff_end
  ))
ORDER BY (c.signed_in_at IS NOT NULL OR cc.email IS NOT NULL OR cc.user_name IS NOT NULL OR cc.display_name IS NOT NULL) DESC,
         c.created_at DESC,
         c.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- The hosted portal's "which merchants am I a customer of" directory, read
-- before any merchant is chosen: the host's own user's customers, never a
-- trusted issuer's with the same subject.
-- name: ListMerchantsForCustomerSubject :many
-- The merchants where the native account signed in itself: a customer row a
-- merchant made or asserted names no account.
SELECT m.id, m.slug, m.environment, m.paired_merchant_id
FROM billing.merchants m
WHERE m.deleted_at IS NULL
  AND m.status = 'active'
  AND m.id IN (SELECT c.merchant_id FROM billing.customers c
               WHERE c.id = sqlc.arg(subject)::uuid AND c.issuer IS NULL AND c.signed_in_at IS NOT NULL)
ORDER BY m.slug, m.environment;

-- name: GetCustomerCollection :one
-- The customer's default card and whether it revoked collection.
SELECT default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: GetCustomerCollectionForShare :one
-- GetCustomerCollection under a shared lock, which waits for a revocation in
-- flight and holds one off until the reader commits.
SELECT default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
FOR SHARE;

-- name: LockCustomerCollection :one
-- GetCustomerCollection under the customer's spend lock (LockCustomerForSpend).
SELECT default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
FOR NO KEY UPDATE;

-- name: SetCustomerDefaultPaymentMethod :exec
UPDATE billing.customers SET default_payment_method_id = sqlc.narg(payment_method_id)::uuid
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: RevokeCustomerCollection :exec
-- The customer revoked its collection agreement: every balance spends only
-- what it holds until a default card is set again.
UPDATE billing.customers SET collection_revoked_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: RestoreCustomerCollection :execrows
-- A default card set again: the merchant's billing modes apply again.
UPDATE billing.customers SET collection_revoked_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
  AND collection_revoked_at IS NOT NULL;

-- name: ListCustomersCollection :many
-- The named customers' default cards and whether each revoked collection,
-- GetCustomerCollection for many; a customer with no row is absent.
SELECT id AS customer_id, default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: ListCustomersDefaultPaymentMethods :many
-- The named customers' default cards; a customer without one is absent.
SELECT id AS customer_id, default_payment_method_id::uuid AS default_payment_method_id
FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND default_payment_method_id IS NOT NULL;

-- name: ListCustomerPaymentSummaries :many
-- Lifetime payment history per customer and currency: settled positive
-- receipts net of succeeded refunds and chargebacks. first_paid_at is the
-- earliest settled positive receipt.
SELECT p.customer_id, p.currency,
    COALESCE(sum(p.amount), 0)::bigint AS net_paid_amount,
    COALESCE(min(p.occurred_at) FILTER (WHERE p.reversal_kind IS NULL), 'epoch'::timestamptz)::timestamptz AS first_paid_at,
    (min(p.occurred_at) FILTER (WHERE p.reversal_kind IS NULL) IS NOT NULL)::boolean AS has_first_paid
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND p.deleted_at IS NULL
  AND (
    (p.reversal_kind IS NULL AND p.amount > 0)
    OR (p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0)
  )
GROUP BY p.customer_id, p.currency
ORDER BY p.customer_id, p.currency;

-- name: SetCustomerUsageSuspension :one
-- Suspends the customer's usage from now, for reason, or with a null reason
-- admits it again; a suspension keeps when it started. Answers the row as
-- it was.
UPDATE billing.customers AS c SET
    usage_suspended_at = CASE WHEN sqlc.narg(reason)::text IS NULL THEN NULL ELSE COALESCE(prior.usage_suspended_at, sqlc.arg(now)::timestamptz) END,
    usage_suspension_reason = sqlc.narg(reason)::text
FROM (SELECT merchant_id, id, usage_suspended_at, usage_suspension_reason FROM billing.customers
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid FOR UPDATE) AS prior
WHERE c.merchant_id = prior.merchant_id AND c.id = prior.id
RETURNING prior.usage_suspended_at AS prior_suspended_at, prior.usage_suspension_reason AS prior_reason;

-- name: ListCustomersUsageSuspension :many
-- The named customers whose usage is suspended.
SELECT id AS customer_id, usage_suspended_at::timestamptz AS suspended_at, usage_suspension_reason::text AS reason
FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND usage_suspended_at IS NOT NULL
ORDER BY id;
