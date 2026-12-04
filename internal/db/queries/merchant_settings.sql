-- name: ReadMerchantSettingsLock :one
SELECT id FROM billing.merchants WHERE id = $1 FOR SHARE;
