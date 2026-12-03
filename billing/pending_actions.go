package billing

// PendingActionBlocker is one of the merchant's controls that holds a
// waiting provider operation, as a forecast item names it: the cause it
// waits on (merchant.readonly as writes_readonly, merchant.limited as
// writes_limited, merchant.rebills, merchant.destructive), as its controls
// stand now.
type PendingActionBlocker string

const (
	// BlockerReadonly: the merchant's writes are readonly; nothing runs.
	BlockerReadonly PendingActionBlocker = "writes_readonly"
	// BlockerLimited: writes are limited, and the operation is the system's,
	// not a person's request.
	BlockerLimited PendingActionBlocker = "writes_limited"
	// BlockerRebillsHeld: rebills are held, and the operation is a charge
	// OpenRails initiates.
	BlockerRebillsHeld PendingActionBlocker = "rebills_held"
	// BlockerDestructiveDisarmed: destructive actions are disarmed, and the
	// operation is destructive (a provider schedule's stop, a card's delete,
	// a refund).
	BlockerDestructiveDisarmed PendingActionBlocker = "destructive_disarmed"
)
