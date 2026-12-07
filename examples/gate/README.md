# Gate

An API whose requests count toward allowances, admitted in process by
`openrails.Gate` (`main.go`) against a hosted or standalone OpenRails
([client: the Gate](../../docs/client.md#allowances-and-the-gate)).
`catalog.yaml` declares the allowances, a product priced in the merchant's own unit `CREDITS` and a $10 pack of 1,000 of them; the merchant declares the unit (`pricing_units: [{code: CREDITS, name: Credits, scale: 2}]`).

- `OPENRAILS_URL`, the merchant's API URL; `OPENRAILS_MERCHANT_ID`, its id;
  `OPENRAILS_API_KEY`, a key holding `merchant:usage:manage` and `merchant:usage:read`.
- A customer is admitted while it holds `starter` (whose level gives it the allowances) and `usage` (the price per unit) and has a balance: grant both and sell it `credits-1000`.
- Each replica is its own gate. Without an outbox, usage captured but not yet
  sent is lost if the process crashes, and never billed.

```sh
openrails catalog apply catalog.yaml   # or Catalog().Apply
OPENRAILS_URL=https://… OPENRAILS_MERCHANT_ID=… OPENRAILS_API_KEY=… go run .
curl -X POST -H "X-Customer-ID: $CUSTOMER" 'localhost:8080/v1/work?units=40'
curl -H "X-Customer-ID: $CUSTOMER" localhost:8080/v1/allowances
```
