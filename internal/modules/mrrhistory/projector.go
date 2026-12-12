package mrrhistory

import (
	"bytes"
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"
)

// MRRLogRow is one raw row from billing.mrr_log fed into ProjectCustomer.
type MRRLogRow struct {
	MerchantID         uuid.UUID
	ID                 uuid.UUID
	SubscriptionID     uuid.UUID
	SubscriptionItemID *uuid.UUID
	CustomerID         uuid.UUID
	Kind               string
	OccurredAt         time.Time
	ChangeID           uuid.UUID
	Currency           *string
	ProductID          *uuid.UUID
	PriceID            *uuid.UUID
	MRRBefore          *int64
	MRR                *int64
	Cause              *string
	Imported           *bool
	Returned           *bool
	Action             *string
	CancelType         *string
	DecidedAt          *time.Time
	EndsAt             *time.Time
	RiskReason         *string
}

// CustomerMeta carries the subscription attributes attached to persisted
// movement lines.
type CustomerMeta struct {
	SubPSP map[uuid.UUID]uuid.UUID
}

// Movement is one customer-level MRR movement matching mrrhistory.Derived's mrr_mv.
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
}

// MovementLine is one subscription-item MRR movement line matching mrrhistory.Derived's mrr_ln.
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
	Imported           bool       `json:"imported"`
	Returned           bool       `json:"returned"`
	Scheduled          bool       `json:"scheduled"`
}

// CancelEpisode is one subscription cancel episode matching mrrhistory.Derived's mrr_ep.
type CancelEpisode struct {
	ID             uuid.UUID  `json:"id"`
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	CustomerID     uuid.UUID  `json:"customer_id"`
	CancelType     string     `json:"cancel_type"`
	DecidedAt      time.Time  `json:"decided_at"`
	EndsAt         time.Time  `json:"ends_at"`
	StatedAt       time.Time  `json:"stated_at"`
	ReversedAt     *time.Time `json:"reversed_at"`
	HasItems       bool       `json:"has_items"`

	// Internal fields carried for event expansion in ProjectCustomer (not serialized to DB).
	statedChange   uuid.UUID
	reversedID     *uuid.UUID
	reversedChange *uuid.UUID
}

// ProjectedCustomer is the complete deterministic Layer-2 projection of one customer.
type ProjectedCustomer struct {
	Movements      []Movement
	MovementLines  []MovementLine
	CancelEpisodes []CancelEpisode
}

type optUUID struct {
	valid bool
	id    uuid.UUID
}

func makeOptUUID(p *uuid.UUID) optUUID {
	if p == nil {
		return optUUID{}
	}
	return optUUID{valid: true, id: *p}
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

func cancelEndAt(cancelType string, decidedAt time.Time, endsAt *time.Time) time.Time {
	if cancelType == "upgrade" || endsAt == nil {
		return decidedAt.UTC()
	}
	return endsAt.UTC()
}

type itemKey struct {
	subID  uuid.UUID
	itemID uuid.UUID
}

type rawEvent struct {
	subID      uuid.UUID
	itemID     uuid.UUID
	customerID uuid.UUID
	at         time.Time
	ord        int
	id         uuid.UUID
	ty         string // "level", "end", "resume"
	currency   string
	productID  uuid.UUID
	priceID    uuid.UUID
	mrrBefore  int64
	mrr        int64
	cause      string
	changeKey  optUUID
	imported   bool
	returned   bool
	c          int
}

type lxRow struct {
	subID       uuid.UUID
	itemID      uuid.UUID
	customerID  uuid.UUID
	occurredAt  time.Time
	ord         int
	id          uuid.UUID
	ty          string
	cause       string
	changeKey   optUUID
	imported    bool
	returned    bool
	hasCurrency bool
	currency    string
	productID   uuid.UUID
	priceID     uuid.UUID
	mrrBefore   int64
	mrrAfter    int64
}

// ProjectCustomer deterministically projects all Layer-2 derived MRR relations
// for a single customer from its billing.mrr_log rows, matching mrrhistory.Derived
// bit-for-bit.
func ProjectCustomer(logs []MRRLogRow, meta CustomerMeta) ProjectedCustomer {
	if len(logs) == 0 {
		return ProjectedCustomer{}
	}

	// Step 1: Collect mrr_items (distinct (sub, item) from level rows) and partition logs by kind.
	subItems := map[uuid.UUID][]uuid.UUID{}
	seenItem := map[itemKey]bool{}
	levelByItem := map[itemKey][]MRRLogRow{}
	cancelBySub := map[uuid.UUID][]MRRLogRow{}
	customerID := logs[0].CustomerID

	for i := range logs {
		r := logs[i]
		r.OccurredAt = r.OccurredAt.UTC()
		if r.DecidedAt != nil {
			t := r.DecidedAt.UTC()
			r.DecidedAt = &t
		}
		if r.EndsAt != nil {
			t := r.EndsAt.UTC()
			r.EndsAt = &t
		}
		switch r.Kind {
		case "level":
			if r.SubscriptionItemID == nil {
				continue
			}
			k := itemKey{subID: r.SubscriptionID, itemID: *r.SubscriptionItemID}
			if !seenItem[k] {
				seenItem[k] = true
				subItems[r.SubscriptionID] = append(subItems[r.SubscriptionID], *r.SubscriptionItemID)
			}
			levelByItem[k] = append(levelByItem[k], r)
		case "cancel":
			cancelBySub[r.SubscriptionID] = append(cancelBySub[r.SubscriptionID], r)
		}
	}

	// Deterministic item ordering per subscription.
	for subID := range subItems {
		slices.SortFunc(subItems[subID], compareUUID)
	}

	// Step 2: mrr_ep (cancel episodes per subscription).
	var episodes []CancelEpisode
	epBySub := map[uuid.UUID][]CancelEpisode{}
	cancelSubs := make([]uuid.UUID, 0, len(cancelBySub))
	for subID := range cancelBySub {
		cancelSubs = append(cancelSubs, subID)
	}
	slices.SortFunc(cancelSubs, compareUUID)

	for _, subID := range cancelSubs {
		rows := cancelBySub[subID]
		slices.SortFunc(rows, func(a, b MRRLogRow) int {
			return cmp.Or(compareTime(a.OccurredAt, b.OccurredAt), compareUUID(a.ID, b.ID))
		})
		hasItems := len(subItems[subID]) > 0
		type epAcc struct {
			id            uuid.UUID
			custID        uuid.UUID
			stRow         *MRRLogRow
			rvRow         *MRRLogRow
			hasDecidedRow bool
		}
		var epList []epAcc
		for i := range rows {
			r := &rows[i]
			action := ""
			if r.Action != nil {
				action = *r.Action
			}
			if action == "decided" {
				epList = append(epList, epAcc{
					id:            r.ID,
					custID:        r.CustomerID,
					stRow:         r,
					hasDecidedRow: true,
				})
				continue
			}
			if len(epList) == 0 {
				continue
			}
			cur := &epList[len(epList)-1]
			if action == "reversed" {
				if cur.rvRow == nil {
					cur.rvRow = r
				}
			} else if cur.rvRow == nil {
				cur.stRow = r
			}
		}
		for _, acc := range epList {
			if !acc.hasDecidedRow || acc.stRow == nil || acc.stRow.CancelType == nil || acc.stRow.DecidedAt == nil {
				continue
			}
			ct := *acc.stRow.CancelType
			decAt := *acc.stRow.DecidedAt
			ep := CancelEpisode{
				ID:             acc.id,
				SubscriptionID: subID,
				CustomerID:     acc.custID,
				CancelType:     ct,
				DecidedAt:      decAt,
				EndsAt:         cancelEndAt(ct, decAt, acc.stRow.EndsAt),
				StatedAt:       acc.stRow.OccurredAt,
				HasItems:       hasItems,
				statedChange:   acc.stRow.ChangeID,
			}
			if acc.rvRow != nil {
				rvAt := acc.rvRow.OccurredAt
				rvID := acc.rvRow.ID
				rvCh := acc.rvRow.ChangeID
				ep.ReversedAt = &rvAt
				ep.reversedID = &rvID
				ep.reversedChange = &rvCh
			}
			episodes = append(episodes, ep)
			if hasItems {
				epBySub[subID] = append(epBySub[subID], ep)
			}
		}
	}

	// Step 3: mrr_ev -> mrr_s1 -> mrr_st -> mrr_lx.
	var allLX []lxRow

	itemKeys := make([]itemKey, 0, len(seenItem))
	for k := range seenItem {
		itemKeys = append(itemKeys, k)
	}
	slices.SortFunc(itemKeys, func(a, b itemKey) int {
		return cmp.Or(compareUUID(a.subID, b.subID), compareUUID(a.itemID, b.itemID))
	})

	for _, ik := range itemKeys {
		var evs []rawEvent
		for _, r := range levelByItem[ik] {
			if r.Currency == nil || r.ProductID == nil || r.PriceID == nil || r.MRRBefore == nil || r.MRR == nil || r.Cause == nil || r.Imported == nil || r.Returned == nil {
				continue
			}
			ch := r.ChangeID
			evs = append(evs, rawEvent{
				subID:      ik.subID,
				itemID:     ik.itemID,
				customerID: r.CustomerID,
				at:         r.OccurredAt,
				ord:        0,
				id:         r.ID,
				ty:         "level",
				currency:   *r.Currency,
				productID:  *r.ProductID,
				priceID:    *r.PriceID,
				mrrBefore:  *r.MRRBefore,
				mrr:        *r.MRR,
				cause:      *r.Cause,
				changeKey:  optUUID{valid: true, id: ch},
				imported:   *r.Imported,
				returned:   *r.Returned,
				c:          0,
			})
		}
		for _, ep := range epBySub[ik.subID] {
			if ep.ReversedAt == nil || ep.EndsAt.Before(*ep.ReversedAt) {
				var ck optUUID
				if !ep.EndsAt.After(ep.StatedAt) {
					ck = optUUID{valid: true, id: ep.statedChange}
				}
				ct := ep.CancelType
				evs = append(evs, rawEvent{
					subID:      ik.subID,
					itemID:     ik.itemID,
					customerID: ep.CustomerID,
					at:         ep.EndsAt,
					ord:        1,
					id:         ep.ID,
					ty:         "end",
					cause:      CancelCause(&ct),
					changeKey:  ck,
					c:          1,
				})
			}
			if ep.ReversedAt != nil && ep.EndsAt.Before(*ep.ReversedAt) {
				evs = append(evs, rawEvent{
					subID:      ik.subID,
					itemID:     ik.itemID,
					customerID: ep.CustomerID,
					at:         *ep.ReversedAt,
					ord:        2,
					id:         *ep.reversedID,
					ty:         "resume",
					cause:      CauseResumed,
					changeKey:  makeOptUUID(ep.reversedChange),
					c:          -1,
				})
			}
		}

		slices.SortFunc(evs, func(a, b rawEvent) int {
			return cmp.Or(compareTime(a.at, b.at), cmp.Compare(a.ord, b.ord), compareUUID(a.id, b.id))
		})

		ended := 0
		hasLevel := false
		var lCur string
		var lProd, lPrice uuid.UUID
		var lMRR int64

		itemLX := make([]lxRow, 0, len(evs))
		for _, s := range evs {
			if s.ty == "level" {
				hasLevel = true
				lCur, lProd, lPrice, lMRR = s.currency, s.productID, s.priceID, s.mrr
			}
			endedBefore := ended
			ended += s.c

			lx := lxRow{
				subID:      s.subID,
				itemID:     s.itemID,
				customerID: s.customerID,
				occurredAt: s.at,
				ord:        s.ord,
				id:         s.id,
				ty:         s.ty,
				cause:      s.cause,
				changeKey:  s.changeKey,
				imported:   s.imported,
				returned:   s.returned,
			}
			if s.ty == "level" {
				lx.hasCurrency = true
				lx.currency, lx.productID, lx.priceID = s.currency, s.productID, s.priceID
			} else if hasLevel {
				lx.hasCurrency = true
				lx.currency, lx.productID, lx.priceID = lCur, lProd, lPrice
			}
			if endedBefore > 0 {
				lx.mrrBefore = 0
			} else if s.ty == "level" {
				lx.mrrBefore = s.mrrBefore
			} else {
				lx.mrrBefore = lMRR
			}
			if ended > 0 {
				lx.mrrAfter = 0
			} else if s.ty == "level" {
				lx.mrrAfter = s.mrr
			} else {
				lx.mrrAfter = lMRR
			}
			itemLX = append(itemLX, lx)
		}
		allLX = append(allLX, itemLX...)
	}

	// Step 4: mrr_lk -> mrr_ls -> mrr_ln.
	type lkRow struct {
		lx          lxRow
		movementKey optUUID
		subMRRPre   int64
		subDelta    int32
		returned    bool
		movementID  *uuid.UUID
	}
	var lkRows []lkRow
	for _, x := range allLX {
		if x.mrrBefore == x.mrrAfter {
			continue
		}
		lkRows = append(lkRows, lkRow{lx: x})
	}

	// mrr_lk: partition by (currency, occurred_at) to compute movement_key.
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
		allImported := true
		for _, idx := range idxs {
			if !lkRows[idx].lx.imported {
				allImported = false
				break
			}
		}
		var fallbackKey optUUID
		if !allImported {
			best := idxs[0]
			for _, idx := range idxs[1:] {
				a, b := lkRows[idx].lx, lkRows[best].lx
				cmpImp := cmp.Compare(boolInt32(a.imported), boolInt32(b.imported))
				if cmp.Or(cmpImp, cmp.Compare(a.ord, b.ord), compareUUID(a.id, b.id), compareUUID(a.itemID, b.itemID)) < 0 {
					best = idx
				}
			}
			fallbackKey = lkRows[best].lx.changeKey
		}
		for _, idx := range idxs {
			if !lkRows[idx].lx.imported {
				lkRows[idx].movementKey = lkRows[idx].lx.changeKey
			} else if !allImported {
				lkRows[idx].movementKey = fallbackKey
			}
		}
	}

	// mrr_ls: partition by (subscription_id, currency) ordered by (occurred_at, ord, id, item_id).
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
			return cmp.Or(compareTime(a.occurredAt, b.occurredAt), cmp.Compare(a.ord, b.ord), compareUUID(a.id, b.id), compareUUID(a.itemID, b.itemID))
		})
		var running int64
		for _, idx := range idxs {
			delta := lkRows[idx].lx.mrrAfter - lkRows[idx].lx.mrrBefore
			lkRows[idx].subMRRPre = running
			subDelta := boolInt32(running+delta > 0) - boolInt32(running > 0)
			lkRows[idx].subDelta = subDelta
			lkRows[idx].returned = lkRows[idx].lx.returned && running == 0
			running += delta
		}
	}

	// mrr_ln: partition by (currency, movement_key, occurred_at) to compute movement_id.
	type movGroupKey struct {
		currency string
		movKey   optUUID
		atMicro  int64
	}
	lkByGroup := map[movGroupKey][]int{}
	for i := range lkRows {
		k := movGroupKey{currency: lkRows[i].lx.currency, movKey: lkRows[i].movementKey, atMicro: lkRows[i].lx.occurredAt.UnixMicro()}
		lkByGroup[k] = append(lkByGroup[k], i)
	}
	for _, idxs := range lkByGroup {
		var sumDelta int64
		best := idxs[0]
		for _, idx := range idxs {
			sumDelta += lkRows[idx].lx.mrrAfter - lkRows[idx].lx.mrrBefore
			a, b := lkRows[idx].lx, lkRows[best].lx
			if cmp.Or(cmp.Compare(a.ord, b.ord), compareUUID(a.id, b.id), compareUUID(a.itemID, b.itemID)) < 0 {
				best = idx
			}
		}
		if sumDelta != 0 {
			movID := lkRows[best].lx.id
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
			CustomerID:         r.lx.customerID,
			PSPID:              meta.SubPSP[r.lx.subID],
			Currency:           r.lx.currency,
			ProductID:          r.lx.productID,
			PriceID:            r.lx.priceID,
			OccurredAt:         r.lx.occurredAt,
			MRRBefore:          r.lx.mrrBefore,
			MRRAfter:           r.lx.mrrAfter,
			Delta:              r.lx.mrrAfter - r.lx.mrrBefore,
			SubscriberDelta:    r.subDelta,
			Cause:              r.lx.cause,
			Imported:           r.lx.imported,
			Returned:           r.returned,
			Scheduled:          !r.lx.changeKey.valid,
		})
	}
	slices.SortFunc(lines, func(a, b MovementLine) int {
		return cmp.Or(compareTime(a.OccurredAt, b.OccurredAt), compareUUID(a.ID, b.ID), compareUUID(a.SubscriptionItemID, b.SubscriptionItemID))
	})

	// Step 6: mrr_m0 -> mrr_m1 -> mrr_m2 -> mrr_m3 -> mrr_mv.
	type m0Key struct {
		id       uuid.UUID
		currency string
		atMicro  int64
	}
	m0Groups := map[m0Key][]MovementLine{}
	for _, l := range lines {
		if l.MovementID == nil {
			continue
		}
		k := m0Key{id: *l.MovementID, currency: l.Currency, atMicro: l.OccurredAt.UnixMicro()}
		m0Groups[k] = append(m0Groups[k], l)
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
		best := grp[0]
		for _, l := range grp {
			delta += l.Delta
			if l.Returned {
				returned = true
			}
			if !l.Scheduled {
				scheduled = false
			}
			if compareCausePriority(l, best) < 0 {
				best = l
			}
		}
		mw := &movWork{
			mov: Movement{
				ID:         k.id,
				CustomerID: customerID,
				Currency:   k.currency,
				OccurredAt: grp[0].OccurredAt,
				Delta:      delta,
				Cause:      best.Cause,
				Scheduled:  scheduled,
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

	// mrr_m3 -> mrr_mv across all currencies of this customer.
	slices.SortFunc(allMovs, func(a, b *movWork) int {
		return cmp.Or(compareTime(a.mov.OccurredAt, b.mov.OccurredAt), compareUUID(a.mov.ID, b.mov.ID), cmp.Compare(a.mov.Currency, b.mov.Currency))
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
		Movements:      movements,
		MovementLines:  lines,
		CancelEpisodes: episodes,
	}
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
