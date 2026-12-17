package mrrhistory

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// MRR causes: why a subscription's MRR changed.
const (
	CauseSubscribed       = "subscribed"
	CauseResumed          = "resumed"
	CauseRenewed          = "renewed"
	CausePriceChange      = "price_change"
	CauseSeatChange       = "seat_change"
	CausePrune            = "prune"
	CauseItemAdded        = "item_added"
	CauseItemRemoved      = "item_removed"
	CauseCanceled         = "canceled"
	CauseMerchantCanceled = "merchant_canceled"
	CauseExpired          = "expired"
	CauseChargeback       = "chargeback"
	CauseUpgrade          = "upgrade"
	CauseUnknown          = "unknown"
)

// CancelCause is the MRR cause of an end reason: expired is a failed payment
// (dunning, a decline, a lapse, an abandoned first payment); unknown is an
// end no one recorded a reason for.
func CancelCause(endReason *string) string {
	if endReason == nil {
		return CauseUnknown
	}
	switch *endReason {
	case "user":
		return CauseCanceled
	case "merchant", "refund":
		return CauseMerchantCanceled
	case "chargeback":
		return CauseChargeback
	case "upgrade":
		return CauseUpgrade
	case "dunning_exhausted", "unpaid_cutoff", "abandoned":
		return CauseExpired
	}
	return CauseUnknown
}

var (
	mrrLineNamespace     = uuid.NewSHA1(uuid.NameSpaceOID, []byte("openrails:mrr_movement_line:v1"))
	mrrMovementNamespace = uuid.NewSHA1(uuid.NameSpaceOID, []byte("openrails:mrr_movement:v1"))
)

// PaidBill is one paid recurring subscription invoice line valued at what it
// paid over its billed cycle.
type PaidBill struct {
	SubscriptionID uuid.UUID
	InvoiceID      uuid.UUID
	PeriodStartsAt time.Time
	PeriodEndsAt   time.Time
	PriceID        uuid.UUID
	Quantity       int32
	MRR            int64
}

// PriorPaidSub is a non-deleted subscription of a customer with payment
// evidence, used to distinguish reactivations from first-ever new sales.
type PriorPaidSub struct {
	SubscriptionID uuid.UUID
	StartedAt      time.Time
}

// SubChange is one relevant billing.subscription_changes row for a subscription.
type SubChange struct {
	ID                 uuid.UUID
	SubscriptionID     uuid.UUID
	OccurredAt         time.Time
	Kind               string
	Decision           *string
	FromStatus         *string
	ToStatus           *string
	FromPriceID        *uuid.UUID
	ToPriceID          *uuid.UUID
	FromQuantity       *int32
	ToQuantity         *int32
	EndReason          *string
	CancelAction       *string
	ToCanceledAt       *time.Time
	ToEndedAt          *time.Time
	SubscriptionItemID *uuid.UUID
	TxXid              uint64
}

// CustomerMRRInput holds the complete primary truth for one customer needed to
// derive its MRR projection deterministically.
type CustomerMRRInput struct {
	MerchantID         uuid.UUID
	CustomerID         uuid.UUID
	MerchantHasLivePSP bool
	PSPLive            map[uuid.UUID]bool
	Subscriptions      []gen.BillingSubscription
	ItemsBySub         map[uuid.UUID][]gen.BillingSubscriptionItem
	ChangesBySub       map[uuid.UUID][]SubChange
	BillsBySub         map[uuid.UUID][]PaidBill
	NMIDeclinesBySub   map[uuid.UUID][]time.Time
	TermsBySub         map[uuid.UUID][]version
	Prices             map[uuid.UUID]*gen.BillingPrice
	HistoryMarks       map[uuid.UUID]*time.Time
	PriorPaid          []PriorPaidSub
}

// Movement is one customer-currency MRR movement stored in billing.mrr_movements.
type Movement struct {
	ID                uuid.UUID `json:"id"`
	CustomerID        uuid.UUID `json:"customer_id"`
	Currency          string    `json:"currency"`
	OccurredAt        time.Time `json:"occurred_at"`
	Delta             int64     `json:"delta"`
	MRRBefore         int64     `json:"mrr_before"`
	MRRAfter          int64     `json:"mrr_after"`
	LogoDelta         int32     `json:"logo_delta"`
	CustomerLogoDelta int32     `json:"customer_logo_delta"`
	CohortAt          time.Time `json:"cohort_at"`
	Cause             string    `json:"cause"`
	Kind              string    `json:"kind"`
	Voluntary         *bool     `json:"voluntary"`
	Scheduled         bool      `json:"scheduled"`
	StatedAt          time.Time `json:"stated_at"`
}

// MovementLine is one subscription-item MRR line stored in billing.mrr_movement_lines.
type MovementLine struct {
	ID                 uuid.UUID  `json:"id"`
	MovementID         *uuid.UUID `json:"movement_id"`
	SubscriptionID     uuid.UUID  `json:"subscription_id"`
	SubscriptionItemID uuid.UUID  `json:"subscription_item_id"`
	CustomerID         uuid.UUID  `json:"customer_id"`
	PSPID              uuid.UUID  `json:"psp_id"`
	Currency           string     `json:"currency"`
	ProductID          uuid.UUID  `json:"product_id"`
	PriceID            uuid.UUID  `json:"price_id"`
	OccurredAt         time.Time  `json:"occurred_at"`
	MRRBefore          int64      `json:"mrr_before"`
	MRRAfter           int64      `json:"mrr_after"`
	Delta              int64      `json:"delta"`
	SubscriberDelta    int32      `json:"subscriber_delta"`
	Cause              string     `json:"cause"`
	Scheduled          bool       `json:"scheduled"`
	StatedAt           time.Time  `json:"stated_at"`
	Seq                int16      `json:"seq"`
}

// CancelEpisode is one subscription cancel episode derived from subscription_changes.
type CancelEpisode struct {
	ID             uuid.UUID
	SubscriptionID uuid.UUID
	CustomerID     uuid.UUID
	EndReason      string
	DecidedAt      time.Time
	EndsAt         time.Time
	StatedAt       time.Time
	ReversedAt     *time.Time

	statedTxXid   uint64
	reversedID    *uuid.UUID
	reversedTxXid uint64
}

// ProjectedCustomer is the deterministic projection of one customer into the 2
// rebuildable MRR tables.
type ProjectedCustomer struct {
	Movements     []Movement
	MovementLines []MovementLine
}

// version is one version of a subscription's provider terms: what its provider
// bills on price from its first due until the next one's.
type version struct {
	from  time.Time
	price uuid.UUID
	terms Terms
}

func inForce(vs []version, at time.Time) *version {
	if len(vs) == 0 {
		return nil
	}
	in := &vs[0]
	for i := range vs {
		if !vs[i].from.After(at) {
			in = &vs[i]
		}
	}
	return in
}

func termsAt(vs []version, price uuid.UUID, at time.Time) *Terms {
	if v := inForce(vs, at); v != nil && v.price == price {
		return &v.terms
	}
	return nil
}

func compareUUID(a, b uuid.UUID) int {
	return bytes.Compare(a[:], b[:])
}

func compareTime(a, b time.Time) int {
	au, bu := a.UTC(), b.UTC()
	if au.Before(bu) {
		return -1
	}
	if au.After(bu) {
		return 1
	}
	return 0
}

func boolInt32(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func cancelEndAt(endReason string, decidedAt time.Time, endsAt *time.Time) time.Time {
	if endReason == "upgrade" || endsAt == nil {
		return truncate(decidedAt)
	}
	return truncate(*endsAt)
}

func endOf(s *gen.BillingSubscription) time.Time {
	if s.EndReason != nil && *s.EndReason == "upgrade" && s.CanceledAt != nil && s.CanceledAt.Before(*s.EndedAt) {
		return truncate(*s.CanceledAt)
	}
	return truncate(*s.EndedAt)
}

// neverPaidConfirmed reports whether zero paid bills on an ended subscription
// is backed by completed transaction coverage (or soft-deletion after end).
func neverPaidConfirmed(s *gen.BillingSubscription, historyMark *time.Time) bool {
	if s.DeletedAt != nil {
		return true
	}
	if s.ProviderReadAt == nil {
		return false
	}
	switch s.Rail {
	case "ccbill":
		return historyMark != nil && s.StartedAt != nil && !historyMark.After(*s.StartedAt)
	case "nmi":
		if historyMark != nil && s.StartedAt != nil && historyMark.After(*s.StartedAt) {
			return false
		}
		return true
	default:
		return true
	}
}

type itemEvent struct {
	subID      uuid.UUID
	itemID     uuid.UUID
	pspID      uuid.UUID
	at         time.Time
	ord        int // 0=level, 1=end, 2=resume, 3=prune
	seq        int16
	ty         string // "level", "end", "resume", "prune"
	currency   string
	productID  uuid.UUID
	priceID    uuid.UUID
	mrrBefore  int64
	mrr        int64
	cause      string
	txXid      uint64
	isBill     bool
	scheduled  bool
	statedAt   time.Time
	c          int
	changeSeed uuid.UUID
}

type lxRow struct {
	subID       uuid.UUID
	itemID      uuid.UUID
	pspID       uuid.UUID
	occurredAt  time.Time
	ord         int
	seq         int16
	ty          string
	cause       string
	txXid       uint64
	isBill      bool
	scheduled   bool
	statedAt    time.Time
	currency    string
	productID   uuid.UUID
	priceID     uuid.UUID
	mrrBefore   int64
	mrrAfter    int64
	hasCurrency bool
	id          uuid.UUID
}

type primarySeg struct {
	at       time.Time
	ord      int
	priceID  uuid.UUID
	qty      int32
	billed   *int64
	txXid    uint64
	isBill   bool
	changeID uuid.UUID
}

type evalStep struct {
	at       time.Time
	currency string
	product  uuid.UUID
	price    uuid.UUID
	qty      int32
	mrr      int64
	txXid    uint64
	isBill   bool
	changeID uuid.UUID
	cause    string
}

// DeriveCustomerMRR deterministically computes a customer's billing.mrr_movements
// and billing.mrr_movement_lines solely from primary billing truth.
func DeriveCustomerMRR(in CustomerMRRInput) ProjectedCustomer {
	if len(in.Subscriptions) == 0 {
		return ProjectedCustomer{}
	}

	subs := slices.Clone(in.Subscriptions)
	slices.SortFunc(subs, func(a, b gen.BillingSubscription) int {
		return compareUUID(a.ID, b.ID)
	})

	var allLX []lxRow

	for i := range subs {
		s := &subs[i]
		// 1. Live-money filter: when a merchant has any live PSP, test PSP
		// subscriptions never contribute MRR.
		if in.MerchantHasLivePSP && !in.PSPLive[s.PspID] {
			continue
		}
		if s.StartedAt == nil {
			continue
		}
		if s.Status == "ended" && s.EndedAt == nil && s.DeletedAt == nil {
			continue
		}

		items := in.ItemsBySub[s.ID]
		if len(items) == 0 {
			continue
		}
		var primaryItem *gen.BillingSubscriptionItem
		var addons []gen.BillingSubscriptionItem
		for j := range items {
			if items[j].IsPrimary {
				primaryItem = &items[j]
			} else {
				addons = append(addons, items[j])
			}
		}
		slices.SortFunc(addons, func(a, b gen.BillingSubscriptionItem) int {
			return compareUUID(a.ID, b.ID)
		})

		changes := slices.Clone(in.ChangesBySub[s.ID])
		slices.SortFunc(changes, func(a, b SubChange) int {
			return cmp.Or(compareTime(a.OccurredAt, b.OccurredAt), compareUUID(a.ID, b.ID))
		})
		bills := slices.Clone(in.BillsBySub[s.ID])
		slices.SortFunc(bills, func(a, b PaidBill) int {
			return cmp.Or(compareTime(a.PeriodStartsAt, b.PeriodStartsAt), compareUUID(a.InvoiceID, b.InvoiceID))
		})
		versions := in.TermsBySub[s.ID]

		// 2. Cancel episodes & prune instant.
		episodes := deriveCancelEpisodes(s, changes)
		var pruneAt *time.Time
		if s.DeletedAt != nil {
			p := truncate(*s.DeletedAt)
			pruneAt = &p
		}

		// Suppress any cancel episode whose end is at or after pruneAt.
		var keptEpisodes []CancelEpisode
		for _, ep := range episodes {
			if pruneAt != nil && !ep.EndsAt.Before(*pruneAt) {
				continue
			}
			keptEpisodes = append(keptEpisodes, ep)
		}

		// Determine terminal end (last unreversed episode's EndsAt, if any).
		var terminalEnd *time.Time
		if len(keptEpisodes) > 0 {
			lastEp := keptEpisodes[len(keptEpisodes)-1]
			if lastEp.ReversedAt == nil {
				e := lastEp.EndsAt
				terminalEnd = &e
			}
		}

		// Check whether an already-ended subscription with 0 paid bills was
		// confirmed never paid (skipping pruned subs that were still live at
		// pruneAt, which must emit new + prune correction).
		endedBeforePrune := s.Status == "ended" && (pruneAt == nil || (s.EndedAt != nil && endOf(s).Before(*pruneAt)))
		if endedBeforePrune && len(bills) == 0 && (pruneAt != nil || neverPaidConfirmed(s, in.HistoryMarks[s.PspID])) {
			continue
		}

		// Creation status change (for same-tx grouping of upgrade replacements).
		var creationAt *time.Time
		var creationTx uint64
		for j := range changes {
			if changes[j].Kind == "status" && changes[j].FromStatus == nil {
				t := truncate(changes[j].OccurredAt)
				creationAt = &t
				creationTx = changes[j].TxXid
				break
			}
		}

		// Bound for when this subscription stops adding MRR permanently.
		stopAt := terminalEnd
		if pruneAt != nil && (stopAt == nil || pruneAt.Before(*stopAt)) {
			stopAt = pruneAt
		}

		// Primary item start instant.
		since := truncate(*s.StartedAt)
		var keptBills []PaidBill
		for _, b := range bills {
			if stopAt != nil && truncate(b.PeriodStartsAt).After(*stopAt) {
				continue
			}
			keptBills = append(keptBills, b)
		}
		if len(keptBills) > 0 && truncate(keptBills[0].PeriodStartsAt).Before(since) {
			since = truncate(keptBills[0].PeriodStartsAt)
		}

		// Emit events per item (primary + add-ons), then apply cancel episodes
		// and prune uniformly to every item that ever had a level.
		type itemRun struct {
			itemID uuid.UUID
			events []itemEvent
		}
		var itemRuns []itemRun

		if primaryItem != nil {
			evs := derivePrimaryEvents(s, primaryItem, since, stopAt, pruneAt, creationAt, creationTx, keptBills, changes, versions, in.Prices,
				in.NMIDeclinesBySub[s.ID])
			if len(evs) > 0 {
				itemRuns = append(itemRuns, itemRun{itemID: primaryItem.ID, events: evs})
			}
		}
		for j := range addons {
			evs := deriveAddonEvents(s, &addons[j], since, stopAt, creationAt, creationTx, changes, in.Prices)
			if len(evs) > 0 {
				itemRuns = append(itemRuns, itemRun{itemID: addons[j].ID, events: evs})
			}
		}

		for _, ir := range itemRuns {
			evs := ir.events
			for _, ep := range keptEpisodes {
				if ep.ReversedAt == nil || ep.EndsAt.Before(*ep.ReversedAt) {
					scheduled := ep.EndsAt.After(ep.StatedAt)
					var txXid uint64
					statedAt := ep.StatedAt
					if !scheduled {
						txXid = ep.statedTxXid
						statedAt = ep.EndsAt
					}
					er := ep.EndReason
					evs = append(evs, itemEvent{
						subID:      s.ID,
						itemID:     ir.itemID,
						pspID:      s.PspID,
						at:         ep.EndsAt,
						ord:        1,
						ty:         "end",
						cause:      CancelCause(&er),
						txXid:      txXid,
						scheduled:  scheduled,
						statedAt:   statedAt,
						c:          1,
						changeSeed: ep.ID,
					})
				}
				if ep.ReversedAt != nil && ep.EndsAt.Before(*ep.ReversedAt) {
					if pruneAt == nil || ep.ReversedAt.Before(*pruneAt) {
						rvID := uuid.Nil
						if ep.reversedID != nil {
							rvID = *ep.reversedID
						}
						evs = append(evs, itemEvent{
							subID:      s.ID,
							itemID:     ir.itemID,
							pspID:      s.PspID,
							at:         *ep.ReversedAt,
							ord:        2,
							ty:         "resume",
							cause:      CauseResumed,
							txXid:      ep.reversedTxXid,
							statedAt:   *ep.ReversedAt,
							c:          -1,
							changeSeed: rvID,
						})
					}
				}
			}
			if pruneAt != nil && (terminalEnd == nil || pruneAt.Before(*terminalEnd)) {
				evs = append(evs, itemEvent{
					subID:    s.ID,
					itemID:   ir.itemID,
					pspID:    s.PspID,
					at:       *pruneAt,
					ord:      3,
					ty:       "prune",
					cause:    CausePrune,
					statedAt: *pruneAt,
					c:        1,
				})
			}

			slices.SortFunc(evs, func(a, b itemEvent) int {
				return cmp.Or(
					compareTime(a.at, b.at),
					cmp.Compare(a.ord, b.ord),
					cmp.Compare(a.seq, b.seq),
					compareUUID(a.changeSeed, b.changeSeed),
				)
			})

			ended := 0
			hasLevel := false
			var lCur string
			var lProd, lPrice uuid.UUID
			var lMRR int64
			seqByAt := map[int64]int16{}
			for _, ev := range evs {
				if ev.ty == "level" {
					hasLevel = true
					lCur, lProd, lPrice, lMRR = ev.currency, ev.productID, ev.priceID, ev.mrr
				}
				endedBefore := ended
				ended += ev.c

				lx := lxRow{
					subID:      ev.subID,
					itemID:     ev.itemID,
					pspID:      ev.pspID,
					occurredAt: ev.at,
					ord:        ev.ord,
					seq:        ev.seq,
					ty:         ev.ty,
					cause:      ev.cause,
					txXid:      ev.txXid,
					isBill:     ev.isBill,
					scheduled:  ev.scheduled,
					statedAt:   ev.statedAt,
				}
				if ev.ty == "level" {
					lx.hasCurrency = true
					lx.currency, lx.productID, lx.priceID = ev.currency, ev.productID, ev.priceID
				} else if hasLevel {
					lx.hasCurrency = true
					lx.currency, lx.productID, lx.priceID = lCur, lProd, lPrice
				}
				if endedBefore > 0 {
					lx.mrrBefore = 0
				} else if ev.ty == "level" {
					lx.mrrBefore = ev.mrrBefore
				} else {
					lx.mrrBefore = lMRR
				}
				if ended > 0 {
					lx.mrrAfter = 0
				} else if ev.ty == "level" {
					lx.mrrAfter = ev.mrr
				} else {
					lx.mrrAfter = lMRR
				}
				if !lx.hasCurrency || lx.mrrBefore == lx.mrrAfter {
					continue
				}
				atMicro := lx.occurredAt.UTC().UnixMicro()
				lx.seq = seqByAt[atMicro]
				seqByAt[atMicro] = lx.seq + 1
				lx.id = deterministicLineID(in.MerchantID, lx.subID, lx.itemID, lx.occurredAt, lx.ord, lx.seq, lx.currency, lx.productID, lx.priceID)
				allLX = append(allLX, lx)
			}
		}
	}

	if len(allLX) == 0 {
		return ProjectedCustomer{}
	}

	return aggregateCustomerMovements(in.MerchantID, in.CustomerID, allLX, in.PriorPaid)
}

func deriveCancelEpisodes(s *gen.BillingSubscription, changes []SubChange) []CancelEpisode {
	type epAcc struct {
		id    uuid.UUID
		stRow *SubChange
		rvRow *SubChange
	}
	var epList []epAcc
	for i := range changes {
		c := &changes[i]
		if c.Kind != "status" || c.CancelAction == nil {
			continue
		}
		switch *c.CancelAction {
		case "decided":
			epList = append(epList, epAcc{id: c.ID, stRow: c})
		case "reversed":
			if len(epList) > 0 && epList[len(epList)-1].rvRow == nil {
				epList[len(epList)-1].rvRow = c
			}
		case "amended":
			if len(epList) > 0 && epList[len(epList)-1].rvRow == nil {
				epList[len(epList)-1].stRow = c
			}
		}
	}
	var out []CancelEpisode
	for _, acc := range epList {
		if acc.stRow == nil || acc.stRow.ToCanceledAt == nil {
			continue
		}
		er := "unknown"
		if acc.stRow.EndReason != nil {
			er = *acc.stRow.EndReason
		}
		decAt := truncate(*acc.stRow.ToCanceledAt)
		statedAt := truncate(acc.stRow.OccurredAt)
		if acc.stRow.CancelAction != nil && *acc.stRow.CancelAction == "decided" && decAt.Before(statedAt) {
			statedAt = decAt
		}
		ep := CancelEpisode{
			ID:             acc.id,
			SubscriptionID: s.ID,
			CustomerID:     s.CustomerID,
			EndReason:      er,
			DecidedAt:      decAt,
			EndsAt:         cancelEndAt(er, decAt, acc.stRow.ToEndedAt),
			StatedAt:       statedAt,
			statedTxXid:    acc.stRow.TxXid,
		}
		if acc.rvRow != nil {
			rvAt := truncate(acc.rvRow.OccurredAt)
			rvID := acc.rvRow.ID
			ep.ReversedAt = &rvAt
			ep.reversedID = &rvID
			ep.reversedTxXid = acc.rvRow.TxXid
		}
		out = append(out, ep)
	}
	// Fallback for direct-SQL test rows with no cancel_action history.
	if len(out) == 0 && (s.Status == "ended" || s.CancelAtPeriodEnd) && s.DeletedAt == nil {
		er := "unknown"
		if s.EndReason != nil {
			er = *s.EndReason
		}
		endsAt := s.EndedAt
		if endsAt == nil && s.CancelAtPeriodEnd {
			endsAt = s.CurrentPeriodEndsAt
		}
		if endsAt != nil || s.Status == "ended" {
			decAt := truncate(s.UpdatedAt)
			if s.CanceledAt != nil {
				decAt = truncate(*s.CanceledAt)
			}
			if endsAt != nil && truncate(*endsAt).Before(decAt) {
				decAt = truncate(*endsAt)
			}
			statedAt := truncate(s.UpdatedAt)
			if decAt.Before(statedAt) {
				statedAt = decAt
			}
			out = append(out, CancelEpisode{
				ID:             s.ID,
				SubscriptionID: s.ID,
				CustomerID:     s.CustomerID,
				EndReason:      er,
				DecidedAt:      decAt,
				EndsAt:         cancelEndAt(er, decAt, endsAt),
				StatedAt:       statedAt,
			})
		}
	}
	return out
}

func derivePrimaryEvents(
	s *gen.BillingSubscription,
	primaryItem *gen.BillingSubscriptionItem,
	since time.Time,
	stopAt, pruneAt, creationAt *time.Time,
	creationTx uint64,
	keptBills []PaidBill,
	changes []SubChange,
	versions []version,
	prices map[uuid.UUID]*gen.BillingPrice,
	declines []time.Time,
) []itemEvent {
	if stopAt != nil && stopAt.Before(since) {
		return nil
	}

	subQty := int32(1)
	if s.Quantity != nil && *s.Quantity > 0 {
		subQty = *s.Quantity
	} else if primaryItem.Quantity != nil && *primaryItem.Quantity > 0 {
		subQty = *primaryItem.Quantity
	}

	// Collect explicit primary price/seat changes. When item_mutations updates
	// the primary item, both kind='price' and kind='item_updated' share TxXid;
	// keep kind='price' and only use kind='item_updated' if no kind='price'
	// shares its TxXid.
	priceTx := map[uint64]bool{}
	var priceChanges []SubChange
	for _, c := range changes {
		if c.Kind == "price" && c.ToPriceID != nil {
			if stopAt != nil && !truncate(c.OccurredAt).Before(*stopAt) {
				continue
			}
			priceTx[c.TxXid] = true
			priceChanges = append(priceChanges, c)
		}
	}
	for _, c := range changes {
		if c.Kind == "item_updated" && c.SubscriptionItemID != nil && *c.SubscriptionItemID == primaryItem.ID {
			if priceTx[c.TxXid] {
				continue
			}
			if stopAt != nil && !truncate(c.OccurredAt).Before(*stopAt) {
				continue
			}
			priceChanges = append(priceChanges, c)
		}
	}
	slices.SortFunc(priceChanges, func(a, b SubChange) int {
		return cmp.Or(compareTime(a.OccurredAt, b.OccurredAt), compareUUID(a.ID, b.ID))
	})

	// First explicit change that transitioned FROM a prior price.
	var firstTransition *SubChange
	for i := range priceChanges {
		if priceChanges[i].FromPriceID != nil {
			firstTransition = &priceChanges[i]
			break
		}
	}

	// Build initial segment at since.
	var initSeg primarySeg
	hasInit := false
	billStartIdx := 0
	if len(keptBills) > 0 && (firstTransition == nil || !truncate(keptBills[0].PeriodStartsAt).After(truncate(firstTransition.OccurredAt))) {
		b := keptBills[0]
		mrr := b.MRR
		initSeg = primarySeg{at: since, ord: 0, priceID: b.PriceID, qty: max(b.Quantity, 1), billed: &mrr, isBill: true}
		hasInit = true
		billStartIdx = 1
	} else if firstTransition != nil && firstTransition.FromPriceID != nil {
		qty := int32(1)
		if firstTransition.FromQuantity != nil && *firstTransition.FromQuantity > 0 {
			qty = *firstTransition.FromQuantity
		}
		initSeg = primarySeg{at: since, ord: 0, priceID: *firstTransition.FromPriceID, qty: qty}
		hasInit = true
	} else if s.PriceID != nil {
		initSeg = primarySeg{at: since, ord: 0, priceID: *s.PriceID, qty: subQty}
		hasInit = true
	}
	if !hasInit || prices[initSeg.priceID] == nil {
		return nil
	}
	if creationAt != nil && creationAt.Equal(since) {
		initSeg.txXid = creationTx
	}

	segs := []primarySeg{initSeg}

	// Add remaining paid bills.
	for n := billStartIdx; n < len(keptBills); n++ {
		b := keptBills[n]
		at := truncate(b.PeriodStartsAt)
		if at.Before(since) {
			at = since
		}
		mrr := b.MRR
		segs = append(segs, primarySeg{at: at, ord: 2, priceID: b.PriceID, qty: max(b.Quantity, 1), billed: &mrr, isBill: true, changeID: b.InvoiceID})
	}

	// Add subsequent provider terms versions.
	if s.PriceID != nil {
		for n := 1; n < len(versions); n++ {
			v := versions[n]
			vFrom := truncate(v.from)
			if v.price == *s.PriceID && vFrom.After(since) && (stopAt == nil || vFrom.Before(*stopAt)) {
				segs = append(segs, primarySeg{at: vFrom, ord: 1, priceID: v.price, qty: subQty})
			}
		}
	}

	// Add explicit price/seat changes (skipping initial pricing where FromPriceID == nil).
	lastQty := initSeg.qty
	lastPrice := initSeg.priceID
	for _, c := range priceChanges {
		if c.FromPriceID == nil {
			continue
		}
		at := truncate(c.OccurredAt)
		if at.Before(since) {
			at = since
		}
		priceID := lastPrice
		if c.ToPriceID != nil {
			priceID = *c.ToPriceID
		}
		qty := lastQty
		if c.ToQuantity != nil && *c.ToQuantity > 0 {
			qty = *c.ToQuantity
		}
		segs = append(segs, primarySeg{at: at, ord: 3, priceID: priceID, qty: qty, txXid: c.TxXid, changeID: c.ID})
		lastPrice, lastQty = priceID, qty
	}

	slices.SortStableFunc(segs, func(a, b primarySeg) int {
		return cmp.Or(compareTime(a.at, b.at), cmp.Compare(a.ord, b.ord), compareUUID(a.changeID, b.changeID))
	})

	// Evaluate segments into concrete (currency, product, price, mrr) steps.
	steps := make([]evalStep, 0, len(segs)+1)
	for _, g := range segs {
		pr := prices[g.priceID]
		if pr == nil {
			continue
		}
		var st evalStep
		st.at, st.product, st.price, st.qty, st.txXid, st.isBill, st.changeID = g.at, pr.ProductID, g.priceID, g.qty, g.txXid, g.isBill, g.changeID
		if g.billed != nil {
			st.currency = models.DerefStr(pr.Currency)
			st.mrr = *g.billed
		} else {
			t := termsAt(versions, g.priceID, g.at)
			st.currency = TermsCurrency(pr, t)
			q := g.qty
			st.mrr = ItemTermsMRR(&q, pr, t)
		}
		steps = append(steps, st)
	}
	if len(steps) == 0 {
		return nil
	}

	// Current live state anchor: when the subscription is live (or ended ahead
	// of its last bill/change) and its current price/terms/quantity yields a
	// different (currency, product, mrr) than the last step, anchor it cleanly.
	if s.PriceID != nil && prices[*s.PriceID] != nil {
		last := steps[len(steps)-1]
		liveStillAdding := pruneAt == nil && (s.Status != "ended" || (stopAt != nil && stopAt.After(last.at)))
		if liveStillAdding {
			pr := prices[*s.PriceID]
			tAt := truncate(s.UpdatedAt)
			if tAt.Before(last.at) {
				tAt = last.at
			}
			t := termsAt(versions, pr.ID, tAt)
			q := subQty
			liveCur := TermsCurrency(pr, t)
			liveMRR := ItemTermsMRR(&q, pr, t)
			if liveCur != last.currency || pr.ProductID != last.product || liveMRR != last.mrr {
				anchorAt := resolveAnchorTime(s, keptBills, versions, last.at, stopAt)
				if stopAt == nil || anchorAt.Before(*stopAt) {
					steps = append(steps, evalStep{
						at:       anchorAt,
						currency: liveCur,
						product:  pr.ProductID,
						price:    pr.ID,
						qty:      subQty,
						mrr:      liveMRR,
					})
				}
			}
		}
	}

	if s.CollectionPolicy == string(models.CollectionPolicyNMISchedule) && len(keptBills) > 0 {
		steps = withNMIPaidGaps(steps, keptBills, declines, stopAt)
	}
	return stepsToEvents(s, primaryItem.ID, CauseSubscribed, steps)
}

// withNMIPaidGaps interrupts priced levels where the card paid for no service.
// Overlapping and adjacent paid windows form one run. Between those runs
// the paid invoices establish the service boundaries. At the live edge a
// decline establishes a lapse; the next period may still be unverified.
func withNMIPaidGaps(steps []evalStep, bills []PaidBill, declines []time.Time, stopAt *time.Time) []evalStep {
	var out []evalStep
	paidThrough := truncate(bills[0].PeriodEndsAt)
	remaining := steps
	gap := func(next time.Time) {
		if stopAt != nil && !paidThrough.Before(*stopAt) {
			return
		}
		i, _ := slices.BinarySearchFunc(declines, paidThrough, compareTime)
		declined := i < len(declines) && (next.IsZero() || declines[i].Before(next))
		if next.IsZero() && !declined {
			return
		}
		n := 0
		for n < len(remaining) && remaining[n].at.Before(paidThrough) {
			n++
		}
		out = append(out, remaining[:n]...)
		last := out[len(out)-1]
		cause := CauseUnknown
		if declined {
			cause = CauseExpired
		}
		out = append(out, evalStep{at: paidThrough, currency: last.currency, product: last.product, price: last.price, qty: last.qty, cause: cause})
		remaining = remaining[n:]
		for len(remaining) > 0 && (next.IsZero() || remaining[0].at.Before(next)) {
			remaining = remaining[1:]
		}
	}
	for _, bill := range bills[1:] {
		start := truncate(bill.PeriodStartsAt)
		if paidThrough.Before(start) {
			gap(start)
		}
		if end := truncate(bill.PeriodEndsAt); end.After(paidThrough) {
			paidThrough = end
		}
	}
	gap(time.Time{})
	return append(out, remaining...)
}

func resolveAnchorTime(s *gen.BillingSubscription, keptBills []PaidBill, versions []version, lastAt time.Time, stopAt *time.Time) time.Time {
	beforeStop := func(t time.Time) bool {
		return stopAt == nil || t.Before(*stopAt)
	}
	if s.CurrentPeriodStartsAt != nil {
		t := truncate(*s.CurrentPeriodStartsAt)
		if t.After(lastAt) && beforeStop(t) {
			return t
		}
	}
	if len(keptBills) > 0 {
		t := truncate(keptBills[len(keptBills)-1].PeriodEndsAt)
		if t.After(lastAt) && beforeStop(t) {
			return t
		}
	}
	if len(versions) > 0 {
		t := truncate(versions[len(versions)-1].from)
		if t.After(lastAt) && beforeStop(t) {
			return t
		}
	}
	t := truncate(s.UpdatedAt)
	if t.Before(lastAt) {
		return lastAt
	}
	return t
}

func deriveAddonEvents(
	s *gen.BillingSubscription,
	it *gen.BillingSubscriptionItem,
	subSince time.Time,
	stopAt, creationAt *time.Time,
	creationTx uint64,
	changes []SubChange,
	prices map[uuid.UUID]*gen.BillingPrice,
) []itemEvent {
	var addedCh *SubChange
	var updatedChs []SubChange
	var removedCh *SubChange
	for i := range changes {
		c := &changes[i]
		if c.SubscriptionItemID == nil || *c.SubscriptionItemID != it.ID {
			continue
		}
		switch c.Kind {
		case "item_added":
			if addedCh == nil {
				addedCh = c
			}
		case "item_updated":
			updatedChs = append(updatedChs, *c)
		case "item_removed":
			if removedCh == nil {
				removedCh = c
			}
		}
	}

	var startAt time.Time
	var entryCause string
	var entryTx uint64
	var initPrice *uuid.UUID
	initQty := int32(1)
	if it.Quantity != nil && *it.Quantity > 0 {
		initQty = *it.Quantity
	}

	if addedCh != nil {
		startAt = truncate(addedCh.OccurredAt)
		entryCause = CauseItemAdded
		entryTx = addedCh.TxXid
		initPrice = addedCh.ToPriceID
		if addedCh.ToQuantity != nil && *addedCh.ToQuantity > 0 {
			initQty = *addedCh.ToQuantity
		}
	} else {
		startAt = truncate(it.CreatedAt)
		if startAt.Equal(truncate(s.CreatedAt)) && subSince.Before(startAt) {
			startAt = subSince
		}
		if startAt.After(subSince) {
			entryCause = CauseItemAdded
		} else {
			entryCause = CauseSubscribed
		}
		if creationAt != nil && creationAt.Equal(startAt) {
			entryTx = creationTx
		}
		if len(updatedChs) > 0 && updatedChs[0].FromPriceID != nil {
			initPrice = updatedChs[0].FromPriceID
			if updatedChs[0].FromQuantity != nil && *updatedChs[0].FromQuantity > 0 {
				initQty = *updatedChs[0].FromQuantity
			}
		} else {
			initPrice = it.PriceID
		}
	}
	if initPrice == nil || prices[*initPrice] == nil {
		return nil
	}
	if stopAt != nil && stopAt.Before(startAt) {
		return nil
	}

	var removedAt *time.Time
	var removeTx uint64
	var removeID uuid.UUID
	if removedCh != nil {
		t := truncate(removedCh.OccurredAt)
		removedAt = &t
		removeTx = removedCh.TxXid
		removeID = removedCh.ID
	} else if it.RemovedAt != nil {
		t := truncate(*it.RemovedAt)
		removedAt = &t
	}
	if removedAt != nil && removedAt.Before(startAt) {
		return nil
	}

	pr0 := prices[*initPrice]
	q0 := initQty
	steps := []evalStep{{
		at:       startAt,
		currency: models.DerefStr(pr0.Currency),
		product:  pr0.ProductID,
		price:    pr0.ID,
		qty:      initQty,
		mrr:      PriceMRR(pr0, &q0),
		txXid:    entryTx,
	}}

	curPrice, curQty := *initPrice, initQty
	for _, c := range updatedChs {
		at := truncate(c.OccurredAt)
		if stopAt != nil && !at.Before(*stopAt) {
			continue
		}
		if removedAt != nil && !at.Before(*removedAt) {
			continue
		}
		if at.Before(startAt) {
			at = startAt
		}
		if c.ToPriceID != nil {
			curPrice = *c.ToPriceID
		}
		if c.ToQuantity != nil && *c.ToQuantity > 0 {
			curQty = *c.ToQuantity
		}
		pr := prices[curPrice]
		if pr == nil {
			continue
		}
		q := curQty
		steps = append(steps, evalStep{
			at:       at,
			currency: models.DerefStr(pr.Currency),
			product:  pr.ProductID,
			price:    pr.ID,
			qty:      curQty,
			mrr:      PriceMRR(pr, &q),
			txXid:    c.TxXid,
			changeID: c.ID,
		})
	}

	evs := stepsToEvents(s, it.ID, entryCause, steps)
	if len(evs) == 0 {
		return nil
	}

	if removedAt != nil && (stopAt == nil || removedAt.Before(*stopAt)) {
		last := steps[len(steps)-1]
		if last.mrr > 0 {
			evs = append(evs, itemEvent{
				subID:      s.ID,
				itemID:     it.ID,
				pspID:      s.PspID,
				at:         *removedAt,
				ord:        0,
				seq:        0,
				ty:         "level",
				currency:   last.currency,
				productID:  last.product,
				priceID:    last.price,
				mrrBefore:  last.mrr,
				mrr:        0,
				cause:      CauseItemRemoved,
				txXid:      removeTx,
				statedAt:   *removedAt,
				changeSeed: removeID,
			})
		}
	}
	return evs
}

// stepsToEvents collapses consecutive identical (currency, product, mrr) steps
// into minimal non-zero level transitions, emitting a leave (seq=0) + enter
// (seq=1) pair for in-place product or currency moves.
func stepsToEvents(s *gen.BillingSubscription, itemID uuid.UUID, entryCause string, steps []evalStep) []itemEvent {
	var out []itemEvent
	var cur *evalStep
	for i := range steps {
		st := steps[i]
		if cur == nil {
			if st.mrr == 0 {
				continue
			}
			out = append(out, itemEvent{
				subID:      s.ID,
				itemID:     itemID,
				pspID:      s.PspID,
				at:         st.at,
				ord:        0,
				seq:        0,
				ty:         "level",
				currency:   st.currency,
				productID:  st.product,
				priceID:    st.price,
				mrrBefore:  0,
				mrr:        st.mrr,
				cause:      entryCause,
				txXid:      st.txXid,
				isBill:     st.isBill,
				statedAt:   st.at,
				changeSeed: st.changeID,
			})
			cp := st
			cur = &cp
			continue
		}
		if st.currency == cur.currency && st.product == cur.product {
			if st.mrr == cur.mrr {
				// Collapse identical level, keeping latest price/qty metadata.
				cur.price, cur.qty = st.price, st.qty
				continue
			}
			cause := CausePriceChange
			if st.price == cur.price && st.qty != cur.qty {
				cause = CauseSeatChange
			}
			if st.cause != "" {
				cause = st.cause
			}
			out = append(out, itemEvent{
				subID:      s.ID,
				itemID:     itemID,
				pspID:      s.PspID,
				at:         st.at,
				ord:        0,
				seq:        0,
				ty:         "level",
				currency:   st.currency,
				productID:  st.product,
				priceID:    st.price,
				mrrBefore:  cur.mrr,
				mrr:        st.mrr,
				cause:      cause,
				txXid:      st.txXid,
				isBill:     st.isBill,
				statedAt:   st.at,
				changeSeed: st.changeID,
			})
			cp := st
			cur = &cp
			continue
		}
		// Product or currency changed: leave previous (seq=0), enter new (seq=1).
		if cur.mrr > 0 {
			out = append(out, itemEvent{
				subID:      s.ID,
				itemID:     itemID,
				pspID:      s.PspID,
				at:         st.at,
				ord:        0,
				seq:        0,
				ty:         "level",
				currency:   cur.currency,
				productID:  cur.product,
				priceID:    cur.price,
				mrrBefore:  cur.mrr,
				mrr:        0,
				cause:      CausePriceChange,
				txXid:      st.txXid,
				isBill:     st.isBill,
				statedAt:   st.at,
				changeSeed: st.changeID,
			})
		}
		if st.mrr > 0 {
			out = append(out, itemEvent{
				subID:      s.ID,
				itemID:     itemID,
				pspID:      s.PspID,
				at:         st.at,
				ord:        0,
				seq:        1,
				ty:         "level",
				currency:   st.currency,
				productID:  st.product,
				priceID:    st.price,
				mrrBefore:  0,
				mrr:        st.mrr,
				cause:      CausePriceChange,
				txXid:      st.txXid,
				isBill:     st.isBill,
				statedAt:   st.at,
				changeSeed: st.changeID,
			})
			cp := st
			cur = &cp
		} else {
			cur = nil
		}
	}
	return out
}

func aggregateCustomerMovements(merchantID, customerID uuid.UUID, allLX []lxRow, priorPaid []PriorPaidSub) ProjectedCustomer {
	type lkRow struct {
		lx         lxRow
		movGroup   uint64
		subDelta   int32
		returned   bool
		movementID *uuid.UUID
	}
	lkRows := make([]lkRow, len(allLX))
	for i := range allLX {
		lkRows[i] = lkRow{lx: allLX[i], movGroup: allLX[i].txXid}
	}

	// Merge non-scheduled bill rows (txXid==0) at the exact same instant as a
	// transactional row in the same currency so they coalesce cleanly.
	type curAtKey struct {
		currency string
		atMicro  int64
	}
	lkByCurAt := map[curAtKey][]int{}
	for i := range lkRows {
		k := curAtKey{currency: lkRows[i].lx.currency, atMicro: lkRows[i].lx.occurredAt.UnixMicro()}
		lkByCurAt[k] = append(lkByCurAt[k], i)
	}
	for _, idxs := range lkByCurAt {
		var nonZeroTx uint64
		bestIdx := -1
		for _, idx := range idxs {
			if lkRows[idx].lx.txXid != 0 {
				if bestIdx < 0 || cmp.Or(
					cmp.Compare(lkRows[idx].lx.ord, lkRows[bestIdx].lx.ord),
					compareUUID(lkRows[idx].lx.id, lkRows[bestIdx].lx.id),
				) < 0 {
					bestIdx = idx
					nonZeroTx = lkRows[idx].lx.txXid
				}
			}
		}
		if nonZeroTx != 0 {
			for _, idx := range idxs {
				if lkRows[idx].lx.txXid == 0 && lkRows[idx].lx.isBill {
					lkRows[idx].movGroup = nonZeroTx
				}
			}
		}
	}

	// Compute per-(subscription, currency) running MRR and subscriber_delta.
	type subCurKey struct {
		subID    uuid.UUID
		currency string
	}
	lkBySubCur := map[subCurKey][]int{}
	for i := range lkRows {
		k := subCurKey{subID: lkRows[i].lx.subID, currency: lkRows[i].lx.currency}
		lkBySubCur[k] = append(lkBySubCur[k], i)
	}
	for _, idxs := range lkBySubCur {
		slices.SortFunc(idxs, func(i, j int) int {
			a, b := lkRows[i].lx, lkRows[j].lx
			return cmp.Or(
				compareTime(a.occurredAt, b.occurredAt),
				cmp.Compare(a.ord, b.ord),
				cmp.Compare(a.seq, b.seq),
				compareUUID(a.id, b.id),
				compareUUID(a.itemID, b.itemID),
			)
		})
		var running int64
		for _, idx := range idxs {
			delta := lkRows[idx].lx.mrrAfter - lkRows[idx].lx.mrrBefore
			lkRows[idx].subDelta = boolInt32(running+delta > 0) - boolInt32(running > 0)
			if running == 0 && delta > 0 {
				lkRows[idx].returned = hasPriorPaidOtherSub(priorPaid, lkRows[idx].lx.subID, lkRows[idx].lx.occurredAt)
			}
			running += delta
		}
	}

	// Group into customer movements by (currency, movGroup, occurred_at).
	type movGroupKey struct {
		currency string
		movGroup uint64
		atMicro  int64
	}
	lkByGroup := map[movGroupKey][]int{}
	for i := range lkRows {
		k := movGroupKey{currency: lkRows[i].lx.currency, movGroup: lkRows[i].movGroup, atMicro: lkRows[i].lx.occurredAt.UnixMicro()}
		lkByGroup[k] = append(lkByGroup[k], i)
	}
	for k, idxs := range lkByGroup {
		var sumDelta int64
		for _, idx := range idxs {
			sumDelta += lkRows[idx].lx.mrrAfter - lkRows[idx].lx.mrrBefore
		}
		if sumDelta != 0 {
			movID := deterministicMovementID(merchantID, customerID, k.currency, k.atMicro, k.movGroup)
			for _, idx := range idxs {
				idCopy := movID
				lkRows[idx].movementID = &idCopy
			}
		}
	}

	lines := make([]MovementLine, 0, len(lkRows))
	for i := range lkRows {
		r := &lkRows[i]
		lines = append(lines, MovementLine{
			ID:                 r.lx.id,
			MovementID:         r.movementID,
			SubscriptionID:     r.lx.subID,
			SubscriptionItemID: r.lx.itemID,
			CustomerID:         customerID,
			PSPID:              r.lx.pspID,
			Currency:           r.lx.currency,
			ProductID:          r.lx.productID,
			PriceID:            r.lx.priceID,
			OccurredAt:         r.lx.occurredAt,
			MRRBefore:          r.lx.mrrBefore,
			MRRAfter:           r.lx.mrrAfter,
			Delta:              r.lx.mrrAfter - r.lx.mrrBefore,
			SubscriberDelta:    r.subDelta,
			Cause:              r.lx.cause,
			Scheduled:          r.lx.scheduled,
			StatedAt:           r.lx.statedAt,
			Seq:                r.lx.seq,
		})
	}
	slices.SortFunc(lines, func(a, b MovementLine) int {
		return cmp.Or(
			compareTime(a.OccurredAt, b.OccurredAt),
			cmp.Compare(a.Seq, b.Seq),
			compareUUID(a.ID, b.ID),
			compareUUID(a.SubscriptionItemID, b.SubscriptionItemID),
		)
	})

	// Build customer-currency movements.
	type m0Key struct {
		id       uuid.UUID
		currency string
		atMicro  int64
	}
	type m0Entry struct {
		line     MovementLine
		returned bool
	}
	m0Groups := map[m0Key][]m0Entry{}
	for i := range lkRows {
		if lkRows[i].movementID == nil {
			continue
		}
		r := &lkRows[i]
		k := m0Key{id: *r.movementID, currency: r.lx.currency, atMicro: r.lx.occurredAt.UnixMicro()}
		m0Groups[k] = append(m0Groups[k], m0Entry{
			line: MovementLine{
				ID:                 r.lx.id,
				MovementID:         r.movementID,
				SubscriptionID:     r.lx.subID,
				SubscriptionItemID: r.lx.itemID,
				Delta:              r.lx.mrrAfter - r.lx.mrrBefore,
				Cause:              r.lx.cause,
				OccurredAt:         r.lx.occurredAt,
				Scheduled:          r.lx.scheduled,
				StatedAt:           r.lx.statedAt,
			},
			returned: r.returned,
		})
	}

	type movWork struct {
		mov      Movement
		earlier  int
		returned bool
	}
	byCurrency := map[string][]*movWork{}
	for k, grp := range m0Groups {
		var delta int64
		returned := false
		scheduled := true
		statedAt := grp[0].line.StatedAt
		best := grp[0].line
		for _, e := range grp {
			delta += e.line.Delta
			if e.returned {
				returned = true
			}
			if !e.line.Scheduled {
				scheduled = false
			}
			if e.line.StatedAt.After(statedAt) {
				statedAt = e.line.StatedAt
			}
			if compareCausePriority(e.line, best) < 0 {
				best = e.line
			}
		}
		if statedAt.After(grp[0].line.OccurredAt) {
			statedAt = grp[0].line.OccurredAt
		}
		mw := &movWork{
			mov: Movement{
				ID:         k.id,
				CustomerID: customerID,
				Currency:   k.currency,
				OccurredAt: grp[0].line.OccurredAt,
				Delta:      delta,
				Cause:      best.Cause,
				Scheduled:  scheduled,
				StatedAt:   statedAt,
			},
			returned: returned,
		}
		byCurrency[k.currency] = append(byCurrency[k.currency], mw)
	}

	var allMovs []*movWork
	for _, grp := range byCurrency {
		slices.SortFunc(grp, func(a, b *movWork) int {
			return cmp.Or(compareTime(a.mov.OccurredAt, b.mov.OccurredAt), compareUUID(a.mov.ID, b.mov.ID))
		})
		cohortAt := grp[0].mov.OccurredAt
		var running int64
		for i, mw := range grp {
			mw.earlier = i
			mw.mov.CohortAt = cohortAt
			mw.mov.MRRBefore = running
			mw.mov.MRRAfter = running + mw.mov.Delta
			mw.mov.LogoDelta = boolInt32(mw.mov.MRRAfter > 0) - boolInt32(mw.mov.MRRBefore > 0)
			running = mw.mov.MRRAfter
			allMovs = append(allMovs, mw)
		}
	}

	slices.SortFunc(allMovs, func(a, b *movWork) int {
		return cmp.Or(
			compareTime(a.mov.OccurredAt, b.mov.OccurredAt),
			compareUUID(a.mov.ID, b.mov.ID),
			cmp.Compare(a.mov.Currency, b.mov.Currency),
		)
	})
	var active int32
	movements := make([]Movement, 0, len(allMovs))
	for _, mw := range allMovs {
		prevActive := active
		active += mw.mov.LogoDelta
		mw.mov.CustomerLogoDelta = boolInt32(active > 0) - boolInt32(prevActive > 0)
		switch {
		case mw.mov.Cause == CausePrune:
			mw.mov.Kind = "correction"
		case mw.mov.MRRBefore == 0:
			if mw.earlier > 0 {
				mw.mov.Kind = "reactivation"
			} else if prevActive > 0 {
				mw.mov.Kind = "new"
			} else if mw.returned {
				mw.mov.Kind = "reactivation"
			} else {
				mw.mov.Kind = "new"
			}
		case mw.mov.MRRAfter == 0:
			mw.mov.Kind = "churn"
		case mw.mov.Delta > 0:
			mw.mov.Kind = "expansion"
		default:
			mw.mov.Kind = "contraction"
		}
		if mw.mov.MRRBefore > 0 && mw.mov.MRRAfter == 0 && mw.mov.Cause != CausePrune {
			v := mw.mov.Cause == CauseCanceled || mw.mov.Cause == CauseMerchantCanceled
			mw.mov.Voluntary = &v
		}
		movements = append(movements, mw.mov)
	}

	return ProjectedCustomer{
		Movements:     movements,
		MovementLines: lines,
	}
}

func hasPriorPaidOtherSub(prior []PriorPaidSub, subID uuid.UUID, occurredAt time.Time) bool {
	for _, p := range prior {
		if p.SubscriptionID != subID && truncate(p.StartedAt).Before(occurredAt) {
			return true
		}
	}
	return false
}

func deterministicLineID(merchantID, subID, itemID uuid.UUID, at time.Time, ord int, seq int16, currency string, productID, priceID uuid.UUID) uuid.UUID {
	data := fmt.Appendf(nil, "%s|%s|%s|%d|%d|%d|%s|%s|%s",
		merchantID, subID, itemID, at.UTC().UnixMicro(), ord, seq, currency, productID, priceID)
	return uuid.NewSHA1(mrrLineNamespace, data)
}

func deterministicMovementID(merchantID, customerID uuid.UUID, currency string, atMicro int64, movGroup uint64) uuid.UUID {
	data := fmt.Appendf(nil, "%s|%s|%s|%d|%d", merchantID, customerID, currency, atMicro, movGroup)
	id := uuid.NewSHA1(mrrMovementNamespace, data)
	// Prefix the first 48 bits with movGroup (pg_current_xact_id()) in big-endian
	// order so deterministic movement IDs naturally sort in exact commit order
	// for same-instant transactions in both Go and SQL (ORDER BY occurred_at, id).
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], movGroup)
	copy(id[0:6], buf[2:8])
	return id
}

func compareCausePriority(a, b MovementLine) int {
	aUpg := 0
	if a.Cause == CauseUpgrade {
		aUpg = 1
	}
	bUpg := 0
	if b.Cause == CauseUpgrade {
		bUpg = 1
	}
	if aUpg != bUpg {
		return cmp.Compare(bUpg, aUpg) // DESC
	}
	if aa, ba := abs64(a.Delta), abs64(b.Delta); aa != ba {
		return cmp.Compare(ba, aa) // DESC
	}
	return cmp.Or(compareUUID(a.SubscriptionID, b.SubscriptionID), compareUUID(a.SubscriptionItemID, b.SubscriptionItemID))
}
