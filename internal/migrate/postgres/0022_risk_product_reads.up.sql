-- At-risk MRR, its change and its recovery read by product take each
-- episode's and closed case's subscription from their instant's index, so
-- they stay index-only range scans.
DROP INDEX billing.mrr_risk_episodes_entered_at_idx;
CREATE INDEX mrr_risk_episodes_entered_at_idx ON billing.mrr_risk_episodes (merchant_id, entered_at)
    INCLUDE (currency, reason, mrr_at_entry, subscription_id);
DROP INDEX billing.mrr_risk_episodes_left_at_idx;
CREATE INDEX mrr_risk_episodes_left_at_idx ON billing.mrr_risk_episodes (merchant_id, left_at)
    INCLUDE (currency, reason, mrr_at_entry, subscription_id) WHERE left_at IS NOT NULL;
DROP INDEX billing.mrr_risk_cases_closed_at_idx;
CREATE INDEX mrr_risk_cases_closed_at_idx ON billing.mrr_risk_cases (merchant_id, closed_at)
    INCLUDE (currency, entry_reason, outcome, mrr_at_exit, subscription_id) WHERE closed_at IS NOT NULL;
