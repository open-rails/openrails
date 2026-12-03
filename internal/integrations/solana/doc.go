// Package solana is the self-custody rail: RPC, Solana Pay settlement, plan
// publishing and subscription pulls on the Subscriptions Delegation Program
// (package subscriptions). There is no third-party account. A Solana PSP is
// a treasury address the merchant controls, on the network its environment
// names (mainnet, devnet, testnet); every endpoint, its secret rpc_url and the
// public one, must report that network's genesis hash before the PSP arms. A
// stored PSP's network never changes.
//
// Crankers are the deployment's keys (Config.Solana, solana.crankers):
// vault_transit (preferred) or local_keypair, each known by the public key it
// holds now. The first publishes new plans; every listed cranker pulls the
// plans its key owns and pays the fees. A plan whose owner no listed cranker
// holds (removed, or its Transit key rotated) is never signed for: its pulls
// wait on solana.plan_owner and its life.block.solana_plan_owner finding
// until a listed cranker holds that key again. openrails_solana_crankers and
// life.solana.cranker_low_gas warn about missing owners and balances below
// 0.05 SOL. Without a cranker, recurring Solana prices are refused at catalog
// apply and pulls park.
//
// Tokens are fixed by network: SOL and USDC on mainnet and devnet, SOL on
// testnet. Recurring plans are USDC, priced in USD, immutable and published on
// catalog apply before anything local is written; a plan's treasury is frozen
// into it. Collection is engine-owned (collection_policy: engine) and only the
// specialized cranker collects it.
//
// A Solana subscription is its subscriptions row: rail_subscription_id is its
// program account, rail_state its wallet and its plan's creation time when it
// subscribed, and its plan (owner, treasury, mint) its price's binding.
//
// A pull is one operation per period, scheduled one minute after the period
// end (or the dunning retry). It waits while a plan change is pending, and a
// change is refused while the pull is due or signed: both take the
// subscription's lock, so only one takes money for a period. Before signing
// it freezes the agreement; the signature and its
// blockhash's last valid height are recorded before sending, and it is signed
// again only once the chain provably never landed it. A finalized pull must
// prove the program call, memo, token credit and destination; its block time
// anchors the paid period. Missed periods are never back-billed: a resume
// pulls once. Insufficient balance dunns; a revoked delegate cancels; RPC and
// gas failures retry without touching the subscriber. Cancellation is local
// and needs no wallet (payment_in_progress while a signed pull is unresolved);
// an on-chain cancel and tier changes are signed by the subscriber.
//
// Solana Pay: each collection has one reference, watched on the collection
// (provider_intents) until 7 days past its credit deadline. Every replica's
// poller walks its finalized signature history from a cursor kept in its
// rail_state; each transfer is judged once. A Token-2022 fee is priced in at
// quote time and mints with a transfer hook are refused. The first transfer
// of at least the quote by expiry plus 30 minutes is credited: its payment
// keeps the payer, recipient, mint and amount. Money not credited (or an
// overpayment's excess) is a record of consistency.ledger.unbooked under the
// transfer (solana-pay:<signature>), never refunded automatically: a person
// settles it and dismisses the record saying how. A transfer seen again is
// recognized by its payment or its record. Open records refuse the billing
// archive. An expired quote's transaction is offered again until the chain
// can no longer include it.
package solana
