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

// CustomerMeta carries the denormalized catalog/subscription attributes
// attached to persisted movement lines.
type CustomerMeta struct {
	SubPSP       map[uuid.UUID]uuid.UUID
	ProductGroup map[uuid.UUID]string
	PricePlan    map[uuid.UUID]string
}

// ItemInterval is one half-open [ValidFrom, ValidTo) interval during which a
// subscription item contributes positive MRR. ValidTo == nil encodes Postgres
// 'infinity'::timestamptz.
type ItemInterval struct {
	SubscriptionID     uuid.UUID  `json:"subscription_id"`
	SubscriptionItemID uuid.UUID  `json:"subscription_item_id"`
	CustomerID         uuid.UUID  `json:"customer_id"`
	ValidFrom          time.Time  `json:"valid_from"`
	ValidTo            *time.Time `json:"valid_to"`
	Currency           string     `json:"currency"`
	ProductID          uuid.UUID  `json:"product_id"`
	PriceID            uuid.UUID  `json:"price_id"`
	MRR                int64      `json:"mrr"`
	RiskReason         *string    `json:"risk_reason"`
}

// Movement is one customer-level MRR movement matching mrrhistory.Derived's mrr_mv.
type Movement struct {
	ID                uuid.UUID  `json:"id"`
	CustomerID        uuid.UUID  `json:"customer_id"`
	Currency          string     `json:"currency"`
	OccurredAt        time.Time  `json:"occurred_at"`
	Delta             int64      `json:"delta"`
	MRRBefore         int64      `json:"mrr_before"`
	MRRAfter          int64      `json:"mrr_after"`
	LogoDelta         int32      `json:"logo_delta"`
	CustomerLogoDelta int32      `json:"customer_logo_delta"`
	CohortAt          time.Time  `json:"cohort_at"`
	RunStartedAt      *time.Time `json:"run_started_at"`
	Cause             string     `json:"cause"`
	Kind              string     `json:"kind"`
	Voluntary         *bool      `json:"voluntary"`
	Scheduled         bool       `json:"scheduled"`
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
	ProductGroup       string     `json:"product_group"`
	PriceID            uuid.UUID  `json:"price_id"`
	PlanKey            string     `json:"plan_key"`
	OccurredAt         time.Time  `json:"occurred_at"`
	MRRBefore          int64      `json:"mrr_before"`
	MRRAfter           int64      `json:"mrr_after"`
	Delta              int64      `json:"delta"`
	SubscriberDelta    int32      `json:"subscriber_delta"`
	SubRunStartedAt    *time.Time `json:"sub_run_started_at"`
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

// RiskCase is one subscription at-risk episode matching mrrhistory.Derived's mrr_cs.
type RiskCase struct {
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	CustomerID     uuid.UUID  `json:"customer_id"`
	Currency       string     `json:"currency"`
	CaseNo         int32      `json:"case_no"`
	OpenedAt       time.Time  `json:"opened_at"`
	EntryReason    *string    `json:"entry_reason"`
	ClosedAt       *time.Time `json:"closed_at"`
	Outcome        *string    `json:"outcome"`
	MRRAtExit      *int64     `json:"mrr_at_exit"`
	Voluntary      *bool      `json:"voluntary"`
	ProductID      *uuid.UUID `json:"product_id"`
}

// ProjectedCustomer is the complete deterministic Layer-2 projection of one customer.
type ProjectedCustomer struct {
	Intervals      []ItemInterval
	Movements      []Movement
	MovementLines  []MovementLine
	CancelEpisodes []CancelEpisode
	RiskCases      []RiskCase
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
	ty         string // "level", "end", "resume", "risk"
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
	riskReason *string
	riskBefore *string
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
	riskAfter   *string
	riskBefore  *string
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
	riskBySub := map[uuid.UUID][]MRRLogRow{}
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
		case "risk":
			riskBySub[r.SubscriptionID] = append(riskBySub[r.SubscriptionID], r)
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
			} else {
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

	// Step 3: Prepare per-subscription risk rows with lag(risk_reason).
	type riskEv struct {
		row        MRRLogRow
		riskBefore *string
	}
	riskEvBySub := map[uuid.UUID][]riskEv{}
	for subID, rows := range riskBySub {
		if len(subItems[subID]) == 0 {
			continue
		}
		slices.SortFunc(rows, func(a, b MRRLogRow) int {
			return cmp.Or(compareTime(a.OccurredAt, b.OccurredAt), compareUUID(a.ID, b.ID))
		})
		out := make([]riskEv, len(rows))
		var prev *string
		for i, r := range rows {
			out[i] = riskEv{row: r, riskBefore: prev}
			prev = r.RiskReason
		}
		riskEvBySub[subID] = out
	}

	// Step 4: mrr_ev -> mrr_s1 -> mrr_st -> mrr_lx + mrr_item_intervals.
	var allLX []lxRow
	var intervals []ItemInterval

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
		for _, rk := range riskEvBySub[ik.subID] {
			ch := rk.row.ChangeID
			evs = append(evs, rawEvent{
				subID:      ik.subID,
				itemID:     ik.itemID,
				customerID: rk.row.CustomerID,
				at:         rk.row.OccurredAt,
				ord:        3,
				id:         rk.row.ID,
				ty:         "risk",
				changeKey:  optUUID{valid: true, id: ch},
				c:          0,
				riskReason: rk.row.RiskReason,
				riskBefore: rk.riskBefore,
			})
		}

		slices.SortFunc(evs, func(a, b rawEvent) int {
			return cmp.Or(compareTime(a.at, b.at), cmp.Compare(a.ord, b.ord), compareUUID(a.id, b.id))
		})

		ended := 0
		hasLevel := false
		var lCur string
		var lProd, lPrice uuid.UUID
		var lMRR int64
		var rRisk *string

		itemLX := make([]lxRow, 0, len(evs))
		for _, s := range evs {
			if s.ty == "level" {
				hasLevel = true
				lCur, lProd, lPrice, lMRR = s.currency, s.productID, s.priceID, s.mrr
			}
			if s.ty == "risk" {
				rRisk = s.riskReason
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
				riskAfter:  rRisk,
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
			if s.ty == "risk" {
				lx.riskBefore = s.riskBefore
			} else {
				lx.riskBefore = rRisk
			}
			itemLX = append(itemLX, lx)
		}
		allLX = append(allLX, itemLX...)

		// Build non-overlapping [valid_from, valid_to) intervals with mrr > 0 for this item.
		var cur *ItemInterval
		for i := 0; i < len(itemLX); {
			t := itemLX[i].occurredAt
			j := i + 1
			for j < len(itemLX) && itemLX[j].occurredAt.Equal(t) {
				j++
			}
			last := itemLX[j-1]
			if cur != nil {
				if last.hasCurrency && last.mrrAfter > 0 &&
					cur.Currency == last.currency &&
					cur.ProductID == last.productID &&
					cur.PriceID == last.priceID &&
					cur.MRR == last.mrrAfter &&
					sameString(cur.RiskReason, last.riskAfter) {
					// Unchanged live state at t; keep current interval open.
				} else {
					vt := t
					cur.ValidTo = &vt
					intervals = append(intervals, *cur)
					cur = nil
					if last.hasCurrency && last.mrrAfter > 0 {
						cur = &ItemInterval{
							SubscriptionID:     ik.subID,
							SubscriptionItemID: ik.itemID,
							CustomerID:         last.customerID,
							ValidFrom:          t,
							Currency:           last.currency,
							ProductID:          last.productID,
							PriceID:            last.priceID,
							MRR:                last.mrrAfter,
							RiskReason:         last.riskAfter,
						}
					}
				}
			} else if last.hasCurrency && last.mrrAfter > 0 {
				cur = &ItemInterval{
					SubscriptionID:     ik.subID,
					SubscriptionItemID: ik.itemID,
					CustomerID:         last.customerID,
					ValidFrom:          t,
					Currency:           last.currency,
					ProductID:          last.productID,
					PriceID:            last.priceID,
					MRR:                last.mrrAfter,
					RiskReason:         last.riskAfter,
				}
			}
			i = j
		}
		if cur != nil {
			intervals = append(intervals, *cur)
		}
	}

	// Step 5: mrr_lk -> mrr_ls -> mrr_ln.
	type lkRow struct {
		lx          lxRow
		movementKey optUUID
		subMRRPre   int64
		subDelta    int32
		subRunStart *time.Time
		returned    bool
		movementID  *uuid.UUID
	}
	var lkRows []lkRow
	for _, x := range allLX {
		if x.ty == "risk" || x.mrrBefore == x.mrrAfter {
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
		var runStart *time.Time
		for _, idx := range idxs {
			delta := lkRows[idx].lx.mrrAfter - lkRows[idx].lx.mrrBefore
			lkRows[idx].subMRRPre = running
			subDelta := boolInt32(running+delta > 0) - boolInt32(running > 0)
			lkRows[idx].subDelta = subDelta
			if subDelta == 1 {
				t := lkRows[idx].lx.occurredAt
				runStart = &t
			}
			lkRows[idx].subRunStart = runStart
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
		pg := meta.ProductGroup[r.lx.productID]
		if pg == "" {
			pg = "prod_" + r.lx.productID.String()
		}
		lines = append(lines, MovementLine{
			ID:                 r.lx.id,
			MovementID:         r.movementID,
			SubscriptionID:     r.lx.subID,
			SubscriptionItemID: r.lx.itemID,
			CustomerID:         r.lx.customerID,
			PSPID:              meta.SubPSP[r.lx.subID],
			Currency:           r.lx.currency,
			ProductID:          r.lx.productID,
			ProductGroup:       pg,
			PriceID:            r.lx.priceID,
			PlanKey:            meta.PricePlan[r.lx.priceID],
			OccurredAt:         r.lx.occurredAt,
			MRRBefore:          r.lx.mrrBefore,
			MRRAfter:           r.lx.mrrAfter,
			Delta:              r.lx.mrrAfter - r.lx.mrrBefore,
			SubscriberDelta:    r.subDelta,
			SubRunStartedAt:    r.subRunStart,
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
		var runStart *time.Time
		for i, mw := range grp {
			mw.earlier = i
			mw.mov.CohortAt = cohortAt
			mw.mov.MRRBefore = running
			mw.mov.MRRAfter = running + mw.mov.Delta
			mw.mov.LogoDelta = boolInt32(mw.mov.MRRAfter > 0) - boolInt32(mw.mov.MRRBefore > 0)
			if mw.mov.LogoDelta == 1 {
				t := mw.mov.OccurredAt
				runStart = &t
			}
			mw.mov.RunStartedAt = runStart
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

	// Step 7: mrr_ri -> mrr_cs (risk cases).
	riskCases := projectRiskCases(allLX, customerID)

	return ProjectedCustomer{
		Intervals:      intervals,
		Movements:      movements,
		MovementLines:  lines,
		CancelEpisodes: episodes,
		RiskCases:      riskCases,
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

func projectRiskCases(allLX []lxRow, customerID uuid.UUID) []RiskCase {
	type riKey struct {
		subID    uuid.UUID
		currency string
		atMicro  int64
	}
	grouped := map[riKey][]lxRow{}
	for _, x := range allLX {
		if !x.hasCurrency {
			continue
		}
		k := riKey{subID: x.subID, currency: x.currency, atMicro: x.occurredAt.UnixMicro()}
		grouped[k] = append(grouped[k], x)
	}
	if len(grouped) == 0 {
		return nil
	}

	type riRow struct {
		subID            uuid.UUID
		currency         string
		at               time.Time
		riskDelta        int64
		mrrDelta         int64
		reason           *string
		productID        uuid.UUID
		superseded       bool
		voluntary        bool
		enteredElsewhere int
		riskAfter        int64
		mrrAfter         int64
	}

	type subAtKey struct {
		subID   uuid.UUID
		atMicro int64
	}
	posCountBySubAt := map[subAtKey]int{}
	riBySubCur := map[struct {
		subID    uuid.UUID
		currency string
	}][]*riRow{}

	for k, rows := range grouped {
		var riskDelta, mrrDelta int64
		var superseded, voluntary bool
		var bestReasonRow *lxRow
		bestProdRow := rows[0]

		for i := range rows {
			x := &rows[i]
			var ra, rb int64
			if x.riskAfter != nil {
				ra = x.mrrAfter
			}
			if x.riskBefore != nil {
				rb = x.mrrBefore
			}
			riskDelta += ra - rb
			mrrDelta += x.mrrAfter - x.mrrBefore
			if x.cause == CausePrune || x.cause == CauseUpgrade {
				superseded = true
			}
			if x.cause == CauseCanceled || x.cause == CauseMerchantCanceled {
				voluntary = true
			}
			if x.riskAfter != nil {
				if bestReasonRow == nil || cmp.Or(cmp.Compare(x.ord, bestReasonRow.ord), compareUUID(x.id, bestReasonRow.id)) < 0 {
					bestReasonRow = x
				}
			}
			// ORDER BY x.ord DESC, x.id DESC, x.subscription_item_id ASC
			if cmp.Or(cmp.Compare(bestProdRow.ord, x.ord), compareUUID(bestProdRow.id, x.id), compareUUID(x.itemID, bestProdRow.itemID)) < 0 {
				bestProdRow = *x
			}
		}
		var reason *string
		if bestReasonRow != nil {
			reason = bestReasonRow.riskAfter
		}
		r := &riRow{
			subID:      k.subID,
			currency:   k.currency,
			at:         rows[0].occurredAt,
			riskDelta:  riskDelta,
			mrrDelta:   mrrDelta,
			reason:     reason,
			productID:  bestProdRow.productID,
			superseded: superseded,
			voluntary:  voluntary,
		}
		if mrrDelta > 0 {
			posCountBySubAt[subAtKey{subID: k.subID, atMicro: k.atMicro}]++
		}
		scKey := struct {
			subID    uuid.UUID
			currency string
		}{subID: k.subID, currency: k.currency}
		riBySubCur[scKey] = append(riBySubCur[scKey], r)
	}

	var cases []RiskCase
	for scKey, rows := range riBySubCur {
		slices.SortFunc(rows, func(a, b *riRow) int { return compareTime(a.at, b.at) })
		var runRisk, runMRR int64
		var caseNo int32
		type caseAcc struct {
			caseNo         int32
			openedAt       time.Time
			entryReason    *string
			closedAt       *time.Time
			outcome        *string
			mrrAtExit      *int64
			voluntary      *bool
			productID      *uuid.UUID
			hasProductTime time.Time
		}
		byCase := map[int32]*caseAcc{}
		var caseOrder []int32
		for _, r := range rows {
			pos := posCountBySubAt[subAtKey{subID: r.subID, atMicro: r.at.UnixMicro()}]
			if r.mrrDelta > 0 {
				r.enteredElsewhere = pos - 1
			} else {
				r.enteredElsewhere = pos
			}
			riskBefore := runRisk
			runRisk += r.riskDelta
			runMRR += r.mrrDelta
			r.riskAfter = runRisk
			r.mrrAfter = runMRR

			if riskBefore == 0 && runRisk > 0 {
				caseNo++
			}
			if caseNo == 0 {
				continue
			}
			closes := riskBefore > 0 && runRisk == 0
			var outcome string
			var exitMRR int64
			if runMRR > 0 {
				outcome = "recovered"
				exitMRR = runMRR
			} else if r.superseded || r.enteredElsewhere > 0 {
				outcome = "superseded"
				exitMRR = riskBefore
			} else {
				outcome = "churned"
				exitMRR = riskBefore
			}

			acc, ok := byCase[caseNo]
			if !ok {
				acc = &caseAcc{
					caseNo:      caseNo,
					openedAt:    r.at,
					entryReason: r.reason,
				}
				byCase[caseNo] = acc
				caseOrder = append(caseOrder, caseNo)
			}
			if closes && acc.closedAt == nil {
				t := r.at
				oc := outcome
				em := exitMRR
				acc.closedAt = &t
				acc.outcome = &oc
				acc.mrrAtExit = &em
				if outcome == "churned" {
					v := r.voluntary
					acc.voluntary = &v
				}
			}
			if runRisk > 0 || closes {
				// array_agg(c.product_id ORDER BY c.at DESC) -> latest at wins.
				if acc.productID == nil || !r.at.Before(acc.hasProductTime) {
					pid := r.productID
					acc.productID = &pid
					acc.hasProductTime = r.at
				}
			}
		}
		for _, cn := range caseOrder {
			acc := byCase[cn]
			cases = append(cases, RiskCase{
				SubscriptionID: scKey.subID,
				CustomerID:     customerID,
				Currency:       scKey.currency,
				CaseNo:         acc.caseNo,
				OpenedAt:       acc.openedAt,
				EntryReason:    acc.entryReason,
				ClosedAt:       acc.closedAt,
				Outcome:        acc.outcome,
				MRRAtExit:      acc.mrrAtExit,
				Voluntary:      acc.voluntary,
				ProductID:      acc.productID,
			})
		}
	}
	slices.SortFunc(cases, func(a, b RiskCase) int {
		return cmp.Or(compareUUID(a.SubscriptionID, b.SubscriptionID), cmp.Compare(a.Currency, b.Currency), cmp.Compare(a.CaseNo, b.CaseNo))
	})
	return cases
}
