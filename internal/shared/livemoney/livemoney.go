// Package livemoney says which money the books count. Once a merchant has a
// live PSP, money a test PSP moved (a test or sandbox account, a devnet) is
// never revenue, cash or MRR; until then its test PSPs' money is all it has,
// and its books show it as a pre-launch check. Money with no PSP (received
// outside OpenRails, credit) always counts.
package livemoney

// Test is SQL true when psp, a PSP id of merchant (column expressions), is a
// test PSP of a merchant that has a live one: money on it counts nowhere. A
// NULL psp is false.
func Test(merchant, psp string) string {
	return `EXISTS (SELECT 1 FROM billing.psps lm_t WHERE lm_t.merchant_id = ` + merchant + ` AND lm_t.id = ` + psp + ` AND NOT lm_t.live
		AND EXISTS (SELECT 1 FROM billing.psps lm_l WHERE lm_l.merchant_id = lm_t.merchant_id AND lm_l.live))`
}

// TestSubscription is SQL true when subscription, a subscription id of
// merchant, is on a PSP Test names: its MRR counts nowhere.
func TestSubscription(merchant, subscription string) string {
	return `EXISTS (SELECT 1 FROM billing.subscriptions lm_s WHERE lm_s.merchant_id = ` + merchant + ` AND lm_s.id = ` + subscription + `
		AND ` + Test("lm_s.merchant_id", "lm_s.psp_id") + `)`
}

// TestGrant is SQL true when payment, the payment id of a wallet grant of
// merchant, is money Test names: the credit it bought counts nowhere. A NULL
// payment (a grant no one paid for here) is false.
func TestGrant(merchant, payment string) string {
	return `EXISTS (SELECT 1 FROM billing.payments lm_p WHERE lm_p.merchant_id = ` + merchant + ` AND lm_p.id = ` + payment + `
		AND ` + Test("lm_p.merchant_id", "lm_p.psp_id") + `)`
}
