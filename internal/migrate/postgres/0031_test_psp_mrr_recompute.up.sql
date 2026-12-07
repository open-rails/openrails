-- A merchant that already has a live PSP counts no MRR of its test PSPs'
-- subscriptions (internal/shared/livemoney). Its persisted projection was
-- built counting them: their customers project again.
INSERT INTO billing.mrr_recompute_queue (merchant_id, customer_id)
SELECT DISTINCT s.merchant_id, s.customer_id
FROM billing.subscriptions s
JOIN billing.psps t ON t.merchant_id = s.merchant_id AND t.id = s.psp_id AND NOT t.live
WHERE EXISTS (SELECT 1 FROM billing.psps l WHERE l.merchant_id = s.merchant_id AND l.live);
