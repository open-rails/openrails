package mrrhistory

import (
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"
)

// HourlyKey keys one UTC 1-hour additive delta bucket in billing.mrr_rollup_hourly.
// uuid.Nil for ProductID means all products; uuid.Nil for PSPID means all PSPs.
type HourlyKey struct {
	Currency  string
	ProductID uuid.UUID
	PSPID     uuid.UUID
	BucketAt  time.Time
}

// HourlyVals holds all additive delta columns for one HourlyKey.
type HourlyVals struct {
	MRRDelta              int64
	LogoDelta             int64
	CustomerLogoDelta     int64
	NewMRR                int64
	ExpansionMRR          int64
	ContractionMRR        int64
	ChurnMRR              int64
	ReactivationMRR       int64
	CorrectionMRR         int64
	NewLogos              int64
	ReactivationLogos     int64
	ChurnLogos            int64
	CorrectionLogos       int64
	VoluntaryChurnLogos   int64
	InvoluntaryChurnLogos int64
	ChargebackChurnLogos  int64
	UnknownChurnLogos     int64
	ScheduledChurnMRR     int64
}

func (v *HourlyVals) add(o HourlyVals) {
	v.MRRDelta += o.MRRDelta
	v.LogoDelta += o.LogoDelta
	v.CustomerLogoDelta += o.CustomerLogoDelta
	v.NewMRR += o.NewMRR
	v.ExpansionMRR += o.ExpansionMRR
	v.ContractionMRR += o.ContractionMRR
	v.ChurnMRR += o.ChurnMRR
	v.ReactivationMRR += o.ReactivationMRR
	v.CorrectionMRR += o.CorrectionMRR
	v.NewLogos += o.NewLogos
	v.ReactivationLogos += o.ReactivationLogos
	v.ChurnLogos += o.ChurnLogos
	v.CorrectionLogos += o.CorrectionLogos
	v.VoluntaryChurnLogos += o.VoluntaryChurnLogos
	v.InvoluntaryChurnLogos += o.InvoluntaryChurnLogos
	v.ChargebackChurnLogos += o.ChargebackChurnLogos
	v.UnknownChurnLogos += o.UnknownChurnLogos
	v.ScheduledChurnMRR += o.ScheduledChurnMRR
}

func (v HourlyVals) sub(o HourlyVals) HourlyVals {
	return HourlyVals{
		MRRDelta:              v.MRRDelta - o.MRRDelta,
		LogoDelta:             v.LogoDelta - o.LogoDelta,
		CustomerLogoDelta:     v.CustomerLogoDelta - o.CustomerLogoDelta,
		NewMRR:                v.NewMRR - o.NewMRR,
		ExpansionMRR:          v.ExpansionMRR - o.ExpansionMRR,
		ContractionMRR:        v.ContractionMRR - o.ContractionMRR,
		ChurnMRR:              v.ChurnMRR - o.ChurnMRR,
		ReactivationMRR:       v.ReactivationMRR - o.ReactivationMRR,
		CorrectionMRR:         v.CorrectionMRR - o.CorrectionMRR,
		NewLogos:              v.NewLogos - o.NewLogos,
		ReactivationLogos:     v.ReactivationLogos - o.ReactivationLogos,
		ChurnLogos:            v.ChurnLogos - o.ChurnLogos,
		CorrectionLogos:       v.CorrectionLogos - o.CorrectionLogos,
		VoluntaryChurnLogos:   v.VoluntaryChurnLogos - o.VoluntaryChurnLogos,
		InvoluntaryChurnLogos: v.InvoluntaryChurnLogos - o.InvoluntaryChurnLogos,
		ChargebackChurnLogos:  v.ChargebackChurnLogos - o.ChargebackChurnLogos,
		UnknownChurnLogos:     v.UnknownChurnLogos - o.UnknownChurnLogos,
		ScheduledChurnMRR:     v.ScheduledChurnMRR - o.ScheduledChurnMRR,
	}
}

func (v HourlyVals) isZero() bool {
	return v == (HourlyVals{})
}

// CohortKey keys one UTC monthly cohort bucket in billing.mrr_cohort_monthly.
// uuid.Nil for ProductID means all products.
type CohortKey struct {
	Currency      string
	ProductID     uuid.UUID
	CohortMonth   string // YYYY-MM-01 UTC
	ActivityMonth string // YYYY-MM-01 UTC
}

// CohortVals holds additive cohort deltas for one CohortKey.
type CohortVals struct {
	CohortMembers int64
	MRRDelta      int64
	LogoDelta     int64
}

func (v *CohortVals) add(o CohortVals) {
	v.CohortMembers += o.CohortMembers
	v.MRRDelta += o.MRRDelta
	v.LogoDelta += o.LogoDelta
}

func (v CohortVals) sub(o CohortVals) CohortVals {
	return CohortVals{
		CohortMembers: v.CohortMembers - o.CohortMembers,
		MRRDelta:      v.MRRDelta - o.MRRDelta,
		LogoDelta:     v.LogoDelta - o.LogoDelta,
	}
}

func (v CohortVals) isZero() bool {
	return v == (CohortVals{})
}

// RetentionKey keys one UTC monthly opening-base retention bucket in billing.mrr_retention_monthly.
// uuid.Nil for ProductID means all products.
type RetentionKey struct {
	Currency  string
	ProductID uuid.UUID
	MonthUTC  string // YYYY-MM-01 UTC
}

// RetentionVals holds additive monthly retention/churn deltas for one RetentionKey.
type RetentionVals struct {
	BaseMRRDrop        int64
	BaseMRRLost        int64
	BaseMRRCorrected   int64
	BasePruned         int64
	ChurnedVoluntary   int64
	ChurnedInvoluntary int64
	ChurnedChargeback  int64
	ChurnedUnknown     int64
}

func (v *RetentionVals) add(o RetentionVals) {
	v.BaseMRRDrop += o.BaseMRRDrop
	v.BaseMRRLost += o.BaseMRRLost
	v.BaseMRRCorrected += o.BaseMRRCorrected
	v.BasePruned += o.BasePruned
	v.ChurnedVoluntary += o.ChurnedVoluntary
	v.ChurnedInvoluntary += o.ChurnedInvoluntary
	v.ChurnedChargeback += o.ChurnedChargeback
	v.ChurnedUnknown += o.ChurnedUnknown
}

func (v RetentionVals) sub(o RetentionVals) RetentionVals {
	return RetentionVals{
		BaseMRRDrop:        v.BaseMRRDrop - o.BaseMRRDrop,
		BaseMRRLost:        v.BaseMRRLost - o.BaseMRRLost,
		BaseMRRCorrected:   v.BaseMRRCorrected - o.BaseMRRCorrected,
		BasePruned:         v.BasePruned - o.BasePruned,
		ChurnedVoluntary:   v.ChurnedVoluntary - o.ChurnedVoluntary,
		ChurnedInvoluntary: v.ChurnedInvoluntary - o.ChurnedInvoluntary,
		ChurnedChargeback:  v.ChurnedChargeback - o.ChurnedChargeback,
		ChurnedUnknown:     v.ChurnedUnknown - o.ChurnedUnknown,
	}
}

func (v RetentionVals) isZero() bool {
	return v == (RetentionVals{})
}

// CustomerRollups holds all Layer-3 rollup contributions for one customer (or a
// diff of customers).
type CustomerRollups struct {
	Hourly    map[HourlyKey]HourlyVals
	Cohort    map[CohortKey]CohortVals
	Retention map[RetentionKey]RetentionVals
}

func newCustomerRollups() CustomerRollups {
	return CustomerRollups{
		Hourly:    map[HourlyKey]HourlyVals{},
		Cohort:    map[CohortKey]CohortVals{},
		Retention: map[RetentionKey]RetentionVals{},
	}
}

func utcMonthDate(t time.Time) string {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

func utcHourBucket(t time.Time) time.Time {
	return t.UTC().Truncate(time.Hour)
}

func churnTypeOf(voluntary *bool, cause string) string {
	if voluntary != nil && *voluntary {
		return "voluntary"
	}
	if cause == CauseChargeback {
		return "chargeback"
	}
	if cause == CauseExpired {
		return "involuntary"
	}
	return "unknown"
}

func addMovementToRollups(r *CustomerRollups, productID uuid.UUID, movs []Movement) {
	if len(movs) == 0 {
		return
	}

	// Hourly deltas & cohort activity deltas.
	seenCohort := map[struct {
		currency    string
		cohortMonth string
	}]bool{}
	type retGroupKey struct {
		currency string
		monthUTC string
	}
	byMonth := map[retGroupKey][]Movement{}

	for _, m := range movs {
		hk := HourlyKey{
			Currency:  m.Currency,
			ProductID: productID,
			PSPID:     uuid.Nil,
			BucketAt:  utcHourBucket(m.OccurredAt),
		}
		hv := r.Hourly[hk]
		hv.MRRDelta += m.Delta
		hv.LogoDelta += int64(m.LogoDelta)
		hv.CustomerLogoDelta += int64(m.CustomerLogoDelta)
		switch m.Kind {
		case "new":
			hv.NewMRR += m.Delta
			hv.NewLogos += int64(m.LogoDelta)
		case "expansion":
			hv.ExpansionMRR += m.Delta
		case "contraction":
			hv.ContractionMRR += m.Delta
		case "churn":
			hv.ChurnMRR += m.Delta
			hv.ChurnLogos += int64(m.LogoDelta)
			lost := -int64(m.LogoDelta)
			switch churnTypeOf(m.Voluntary, m.Cause) {
			case "voluntary":
				hv.VoluntaryChurnLogos += lost
			case "involuntary":
				hv.InvoluntaryChurnLogos += lost
			case "chargeback":
				hv.ChargebackChurnLogos += lost
			default:
				hv.UnknownChurnLogos += lost
			}
		case "reactivation":
			hv.ReactivationMRR += m.Delta
			hv.ReactivationLogos += int64(m.LogoDelta)
		case "correction":
			hv.CorrectionMRR += m.Delta
			hv.CorrectionLogos += int64(m.LogoDelta)
		}
		if m.Scheduled && productID == uuid.Nil {
			hv.ScheduledChurnMRR += m.Delta
		}
		r.Hourly[hk] = hv

		cm := utcMonthDate(m.CohortAt)
		am := utcMonthDate(m.OccurredAt)
		if am < cm {
			am = cm
		}
		ckKey := struct {
			currency    string
			cohortMonth string
		}{currency: m.Currency, cohortMonth: cm}
		if !seenCohort[ckKey] {
			seenCohort[ckKey] = true
			mk := CohortKey{Currency: m.Currency, ProductID: productID, CohortMonth: cm, ActivityMonth: cm}
			cv := r.Cohort[mk]
			cv.CohortMembers++
			r.Cohort[mk] = cv
		}
		ck := CohortKey{Currency: m.Currency, ProductID: productID, CohortMonth: cm, ActivityMonth: am}
		cv := r.Cohort[ck]
		cv.MRRDelta += m.Delta
		cv.LogoDelta += int64(m.LogoDelta)
		r.Cohort[ck] = cv

		mk := retGroupKey{currency: m.Currency, monthUTC: utcMonthDate(m.OccurredAt)}
		byMonth[mk] = append(byMonth[mk], m)
	}

	// Opening-base monthly retention/churn deltas (exact telescoping match to compileMRRBase).
	for mk, grp := range byMonth {
		slices.SortFunc(grp, func(a, b Movement) int {
			return cmp.Or(compareTime(a.OccurredAt, b.OccurredAt), compareUUID(a.ID, b.ID))
		})
		var prefresh []Movement
		for _, m := range grp {
			if m.LogoDelta == 1 {
				break
			}
			prefresh = append(prefresh, m)
		}
		if len(prefresh) == 0 {
			continue
		}
		held := prefresh[0].MRRBefore
		var totalLost, totalDropped int64
		var rv RetentionVals
		for _, m := range prefresh {
			switch m.Kind {
			case "expansion":
				totalDropped += -m.Delta
			case "contraction":
				totalLost += -m.Delta
				totalDropped += -m.Delta
			case "churn":
				totalLost += -m.Delta
				totalDropped += -m.Delta
				lost := -int64(m.LogoDelta)
				switch churnTypeOf(m.Voluntary, m.Cause) {
				case "voluntary":
					rv.ChurnedVoluntary += lost
				case "involuntary":
					rv.ChurnedInvoluntary += lost
				case "chargeback":
					rv.ChurnedChargeback += lost
				default:
					rv.ChurnedUnknown += lost
				}
			case "correction":
				rv.BaseMRRCorrected += -m.Delta
				rv.BasePruned += -int64(m.LogoDelta)
			}
		}
		rv.BaseMRRLost = min(totalLost, held)
		rv.BaseMRRDrop = min(totalDropped, held)
		if !rv.isZero() {
			rk := RetentionKey{Currency: mk.currency, ProductID: productID, MonthUTC: mk.monthUTC}
			cur := r.Retention[rk]
			cur.add(rv)
			r.Retention[rk] = cur
		}
	}
}

type curMovKey struct {
	currency string
	id       uuid.UUID
}

// BuildCustomerRollups derives a single customer's exact Layer-3 rollup
// contributions (all-products, per-product, per-PSP, and per-(product, PSP))
// from its Layer-2 movements and movement lines.
func BuildCustomerRollups(movements []Movement, lines []MovementLine) CustomerRollups {
	r := newCustomerRollups()

	// Slice A: customer-level across all products and all PSPs (product_id=Nil, psp_id=Nil).
	addMovementToRollups(&r, uuid.Nil, movements)

	if len(lines) == 0 {
		return r
	}

	// Identify first-in-currency reactivation movement_ids (matching lineMovements' rb join).
	firstReactivationMov := map[curMovKey]bool{}
	movByCur := map[string][]Movement{}
	for _, m := range movements {
		movByCur[m.Currency] = append(movByCur[m.Currency], m)
	}
	for cur, grp := range movByCur {
		slices.SortFunc(grp, func(a, b Movement) int {
			return cmp.Or(compareTime(a.OccurredAt, b.OccurredAt), compareUUID(a.ID, b.ID))
		})
		if len(grp) > 0 && grp[0].Kind == "reactivation" {
			firstReactivationMov[curMovKey{currency: cur, id: grp[0].ID}] = true
		}
	}

	// Slice B: per-product customer-level unit movements (matching lineMovements by product_id).
	linesByProd := map[uuid.UUID][]MovementLine{}
	for _, l := range lines {
		linesByProd[l.ProductID] = append(linesByProd[l.ProductID], l)
	}
	for prodID, prodLines := range linesByProd {
		prodMovs := buildProductUnitMovements(prodLines, firstReactivationMov)
		addMovementToRollups(&r, prodID, prodMovs)
		// Only record per-product scheduled_churn_mrr on non-zero product movements
		// so zero-netting same-instant product lines never create ghost hourly rows.
		for _, pm := range prodMovs {
			if !pm.Scheduled {
				continue
			}
			hk := HourlyKey{
				Currency:  pm.Currency,
				ProductID: prodID,
				PSPID:     uuid.Nil,
				BucketAt:  utcHourBucket(pm.OccurredAt),
			}
			hv := r.Hourly[hk]
			hv.ScheduledChurnMRR += pm.Delta
			r.Hourly[hk] = hv
		}
	}

	// Slice C: per-PSP (product_id=Nil, psp_id=S) and per-(product, PSP) (product_id=P, psp_id=S)
	// subscription-level deltas (matching pspUnitLines).
	addPSPUnitRollups(&r, lines, false)
	addPSPUnitRollups(&r, lines, true)

	return r
}

func buildProductUnitMovements(prodLines []MovementLine, firstReactivationMov map[curMovKey]bool) []Movement {
	type grpKey struct {
		currency string
		atMicro  int64
	}
	groups := map[grpKey][]MovementLine{}
	for _, l := range prodLines {
		k := grpKey{currency: l.Currency, atMicro: l.OccurredAt.UnixMicro()}
		groups[k] = append(groups[k], l)
	}

	type work struct {
		mov      Movement
		returned bool
	}
	byCur := map[string][]*work{}
	for k, grp := range groups {
		var delta int64
		returned := false
		scheduled := true
		bestCause := grp[0]
		var movID *uuid.UUID
		minID := grp[0].ID
		for _, l := range grp {
			delta += l.Delta
			if l.MovementID != nil && firstReactivationMov[curMovKey{currency: k.currency, id: *l.MovementID}] {
				returned = true
			}
			if !l.Scheduled {
				scheduled = false
			}
			if compareCausePriority(l, bestCause) < 0 {
				bestCause = l
			}
			if l.MovementID != nil && (movID == nil || compareUUID(*l.MovementID, *movID) < 0) {
				cp := *l.MovementID
				movID = &cp
			}
			if compareUUID(l.ID, minID) < 0 {
				minID = l.ID
			}
		}
		if delta == 0 {
			continue
		}
		id := minID
		if movID != nil {
			id = *movID
		}
		byCur[k.currency] = append(byCur[k.currency], &work{
			mov: Movement{
				ID:         id,
				CustomerID: grp[0].CustomerID,
				Currency:   k.currency,
				OccurredAt: grp[0].OccurredAt,
				Delta:      delta,
				Cause:      bestCause.Cause,
				Scheduled:  scheduled,
			},
			returned: returned,
		})
	}

	var all []*work
	for _, grp := range byCur {
		slices.SortFunc(grp, func(a, b *work) int { return compareTime(a.mov.OccurredAt, b.mov.OccurredAt) })
		cohortAt := grp[0].mov.OccurredAt
		var running int64
		for i, w := range grp {
			w.mov.CohortAt = cohortAt
			w.mov.MRRBefore = running
			w.mov.MRRAfter = running + w.mov.Delta
			w.mov.LogoDelta = boolInt32(w.mov.MRRAfter > 0) - boolInt32(w.mov.MRRBefore > 0)
			switch {
			case w.mov.Cause == CausePrune:
				w.mov.Kind = "correction"
			case w.mov.MRRBefore == 0:
				if i > 0 || w.returned {
					w.mov.Kind = "reactivation"
				} else {
					w.mov.Kind = "new"
				}
			case w.mov.MRRAfter == 0:
				w.mov.Kind = "churn"
			case w.mov.Delta > 0:
				w.mov.Kind = "expansion"
			default:
				w.mov.Kind = "contraction"
			}
			if w.mov.MRRBefore > 0 && w.mov.MRRAfter == 0 && w.mov.Cause != CausePrune {
				v := w.mov.Cause == CauseCanceled || w.mov.Cause == CauseMerchantCanceled
				w.mov.Voluntary = &v
			}
			running = w.mov.MRRAfter
			all = append(all, w)
		}
	}

	slices.SortFunc(all, func(a, b *work) int {
		return cmp.Or(compareTime(a.mov.OccurredAt, b.mov.OccurredAt), cmp.Compare(a.mov.Currency, b.mov.Currency))
	})
	var active int32
	out := make([]Movement, 0, len(all))
	for _, w := range all {
		prev := active
		active += w.mov.LogoDelta
		w.mov.CustomerLogoDelta = boolInt32(active > 0) - boolInt32(prev > 0)
		out = append(out, w.mov)
	}
	return out
}

func addPSPUnitRollups(r *CustomerRollups, lines []MovementLine, byProduct bool) {
	type grpKey struct {
		subID     uuid.UUID
		productID uuid.UUID
		movID     optUUID
		currency  string
		atMicro   int64
		pspID     uuid.UUID
	}
	groups := map[grpKey][]MovementLine{}
	for _, l := range lines {
		if l.PSPID == uuid.Nil {
			continue
		}
		pid := uuid.Nil
		if byProduct {
			pid = l.ProductID
		}
		k := grpKey{
			subID:     l.SubscriptionID,
			productID: pid,
			movID:     makeOptUUID(l.MovementID),
			currency:  l.Currency,
			atMicro:   l.OccurredAt.UnixMicro(),
			pspID:     l.PSPID,
		}
		groups[k] = append(groups[k], l)
	}

	type unitRow struct {
		id        uuid.UUID
		productID uuid.UUID
		pspID     uuid.UUID
		currency  string
		at        time.Time
		delta     int64
	}
	type partKey struct {
		subID     uuid.UUID
		productID uuid.UUID
		currency  string
	}
	parts := map[partKey][]unitRow{}
	for k, grp := range groups {
		var delta int64
		minID := grp[0].ID
		for _, l := range grp {
			delta += l.Delta
			if compareUUID(l.ID, minID) < 0 {
				minID = l.ID
			}
		}
		if delta == 0 {
			continue
		}
		id := minID
		if k.movID.valid {
			id = k.movID.id
		}
		pk := partKey{subID: k.subID, productID: k.productID, currency: k.currency}
		parts[pk] = append(parts[pk], unitRow{
			id:        id,
			productID: k.productID,
			pspID:     k.pspID,
			currency:  k.currency,
			at:        grp[0].OccurredAt,
			delta:     delta,
		})
	}

	for _, rows := range parts {
		slices.SortFunc(rows, func(a, b unitRow) int {
			return cmp.Or(compareTime(a.at, b.at), compareUUID(a.id, b.id))
		})
		var running int64
		for _, row := range rows {
			before := running
			running += row.delta
			subDelta := boolInt32(running > 0) - boolInt32(before > 0)
			hk := HourlyKey{
				Currency:  row.currency,
				ProductID: row.productID,
				PSPID:     row.pspID,
				BucketAt:  utcHourBucket(row.at),
			}
			hv := r.Hourly[hk]
			hv.MRRDelta += row.delta
			hv.LogoDelta += int64(subDelta)
			r.Hourly[hk] = hv
		}
	}
}

// DiffCustomerRollups returns the exact compensating delta (+next - prev),
// omitting keys whose net delta is zero.
func DiffCustomerRollups(prev, next CustomerRollups) CustomerRollups {
	diff := newCustomerRollups()

	for k, nv := range next.Hourly {
		d := nv.sub(prev.Hourly[k])
		if !d.isZero() {
			diff.Hourly[k] = d
		}
	}
	for k, pv := range prev.Hourly {
		if _, ok := next.Hourly[k]; !ok {
			d := (HourlyVals{}).sub(pv)
			if !d.isZero() {
				diff.Hourly[k] = d
			}
		}
	}

	for k, nv := range next.Cohort {
		d := nv.sub(prev.Cohort[k])
		if !d.isZero() {
			diff.Cohort[k] = d
		}
	}
	for k, pv := range prev.Cohort {
		if _, ok := next.Cohort[k]; !ok {
			d := (CohortVals{}).sub(pv)
			if !d.isZero() {
				diff.Cohort[k] = d
			}
		}
	}

	for k, nv := range next.Retention {
		d := nv.sub(prev.Retention[k])
		if !d.isZero() {
			diff.Retention[k] = d
		}
	}
	for k, pv := range prev.Retention {
		if _, ok := next.Retention[k]; !ok {
			d := (RetentionVals{}).sub(pv)
			if !d.isZero() {
				diff.Retention[k] = d
			}
		}
	}

	return diff
}

// MergeRollups adds src into dst in place, removing keys that cancel to zero.
func MergeRollups(dst *CustomerRollups, src CustomerRollups) {
	for k, v := range src.Hourly {
		cur := dst.Hourly[k]
		cur.add(v)
		if cur.isZero() {
			delete(dst.Hourly, k)
		} else {
			dst.Hourly[k] = cur
		}
	}
	for k, v := range src.Cohort {
		cur := dst.Cohort[k]
		cur.add(v)
		if cur.isZero() {
			delete(dst.Cohort, k)
		} else {
			dst.Cohort[k] = cur
		}
	}
	for k, v := range src.Retention {
		cur := dst.Retention[k]
		cur.add(v)
		if cur.isZero() {
			delete(dst.Retention, k)
		} else {
			dst.Retention[k] = cur
		}
	}
}
