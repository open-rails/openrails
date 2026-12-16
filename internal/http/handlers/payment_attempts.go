package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ListPaymentAttempts lists the merchant's payment attempts, newest first.
//
//	GET /admin/payment-attempts?kind&owner&outcome&decline_cause&reason&response_code&card_entry&source&observed_via&avs_result&cvv_result&psp_id&customer_id&payment_id&invoice_id&subscription_id&renewal_due_at&since&until&limit&offset
//
// A text filter takes one value or a comma-separated list.
func ListPaymentAttempts(r *httprequest.Request) {
	mid, ok := readScope(r)
	if !ok {
		return
	}
	var query billing.PaymentAttemptListParams
	if !bindList(r, &query, &query.PageRequest) {
		return
	}
	ids, ok := listIDs(r, query.IDs)
	if !ok {
		return
	}
	if ids != nil {
		rows, err := r.State.DB.ReadGen(r.Request.Context()).ListPaymentAttemptsByIDs(r.Request.Context(), gen.ListPaymentAttemptsByIDsParams{MerchantID: mid, Ids: uuidutil.Of(ids)})
		if err != nil {
			r.InternalError("payment attempts could not be listed", err)
			return
		}
		out, err := pagination.MapErr(billing.ListPage[gen.BillingPaymentAttempt]{Items: rows}, paymentAttemptToAPI)
		if err != nil {
			r.InternalError("failed to show payment attempts", err)
			return
		}
		r.SuccessJSON(withAttemptContacts(r, out))
		return
	}
	params := gen.ListPaymentAttemptsParams{
		MerchantID: mid, Kinds: filled(query.Kind), Owners: filled(query.Owner), Outcomes: filled(query.Outcome), DeclineCauses: filled(query.DeclineCause), Reasons: filled(query.Reason),
		ResponseCodes: filled(query.ResponseCode), CardEntries: filled(query.CardEntry), Sources: filled(query.Source), ObservedVias: filled(query.ObservedVia),
		AvsResults: filled(query.AVSResult), CvvResults: filled(query.CVVResult), PspID: idOf(query.PSPID), CustomerID: idOf(query.CustomerID),
		PaymentID: idOf(query.PaymentID), InvoiceID: idOf(query.InvoiceID), SubscriptionID: idOf(query.SubscriptionID), FailoverGroupID: query.FailoverGroupID, RenewalDueAt: timeutil.Instant(query.RenewalDueAt),
		TransactionIds: filled(query.TransactionID), Since: timeutil.Instant(query.From), Until: timeutil.Instant(query.To),
	}
	limit, ok := keyset(r, query.PageRequest, &params.AfterAt, &params.AfterID)
	if !ok {
		return
	}
	params.RowLimit = pagination.Fetch(limit)
	rows, err := r.State.DB.ReadGen(r.Request.Context()).ListPaymentAttempts(r.Request.Context(), params)
	if err != nil {
		r.InternalError("payment attempts could not be listed", err)
		return
	}
	page := pagination.Cut(rows, limit, func(a gen.BillingPaymentAttempt) any { return pagination.TimeID{At: a.AttemptedAt, ID: a.ID} })
	out, err := pagination.MapErr(page, paymentAttemptToAPI)
	if err != nil {
		r.InternalError("failed to show payment attempts", err)
		return
	}
	r.SuccessJSON(withAttemptContacts(r, out))
}

// withAttemptContacts names each attempt's customer by its directory
// contact, in one lookup.
func withAttemptContacts(r *httprequest.Request, page billing.ListPage[billing.PaymentAttempt]) billing.ListPage[billing.PaymentAttempt] {
	customers := make([]billing.CustomerID, len(page.Items))
	for i, a := range page.Items {
		customers[i] = a.CustomerID
	}
	contacts := customerContacts(r, customers)
	for i := range page.Items {
		page.Items[i].CustomerContact = contacts[page.Items[i].CustomerID]
	}
	return page
}

// GetPaymentAttempt reads one payment attempt.
//
//	GET /admin/payment-attempts/{id}
func GetPaymentAttempt(r *httprequest.Request) {
	mid, ok := readScope(r)
	if !ok {
		return
	}
	id, err := billing.ParsePaymentAttemptID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid payment attempt id").WithParam("id"))
		return
	}
	row, err := r.State.DB.ReadGen(r.Request.Context()).GetPaymentAttempt(r.Request.Context(), gen.GetPaymentAttemptParams{MerchantID: mid, ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		r.ErrorCode(billing.CodeResourceNotFound, "payment attempt not found")
		return
	}
	if err != nil {
		r.InternalError("payment attempt could not be read", err)
		return
	}
	out, err := paymentAttemptToAPI(row)
	if err != nil {
		r.InternalError("failed to show the payment attempt", err)
		return
	}
	if contacts := customerContacts(r, []billing.CustomerID{out.CustomerID}); contacts != nil {
		out.CustomerContact = contacts[out.CustomerID]
	}
	r.JSON(http.StatusOK, out)
}

// An engine renewal nothing attempted by its deadline is listed as missed.
var (
	engineRenewalDeadline = metrics.EngineRenewalDeadline.Seconds()
	solanaRenewalDeadline = metrics.SolanaRenewalDeadline.Seconds()
)

// ListRenewals lists the merchant's renewals, latest due first.
//
//	GET /admin/renewals?owner&first_outcome&miss_reason&outcome&psp_id&subscription_id&due_from&due_to&limit&cursor
//
// A text filter takes one value or a comma-separated list.
func ListRenewals(r *httprequest.Request) {
	mid, ok := readScope(r)
	if !ok {
		return
	}
	var query billing.RenewalListParams
	if !bindList(r, &query, &query.PageRequest) {
		return
	}
	ids, ok := listIDs(r, query.IDs)
	if !ok {
		return
	}
	if ids != nil {
		// A renewal is named by its subscription and due: read those
		// subscriptions' renewals at those dues, then keep the named.
		named := make(map[string]bool, len(ids))
		subs, dues := make([]uuid.UUID, 0, len(ids)), make([]time.Time, 0, len(ids))
		for _, id := range ids {
			named[id.String()] = true
			subs, dues = append(subs, id.Subscription.UUID()), append(dues, id.DueAt)
		}
		rows, err := r.State.DB.ReadGen(r.Request.Context()).ListRenewals(r.Request.Context(), gen.ListRenewalsParams{
			MerchantID: mid, SubscriptionIds: subs, Dues: dues, Now: r.Clock.Now(), EngineDeadlineSeconds: engineRenewalDeadline, SolanaDeadlineSeconds: solanaRenewalDeadline,
			RowLimit: billing.MaxBatchItems * billing.MaxBatchItems,
		})
		if err != nil {
			r.InternalError("renewals could not be listed", err)
			return
		}
		page := billing.ListPage[billing.Renewal]{Items: []billing.Renewal{}}
		for _, row := range rows {
			renewal, err := renewalToAPI(row)
			if err != nil {
				r.InternalError("failed to show renewals", err)
				return
			}
			if named[renewal.ID.String()] {
				page.Items = append(page.Items, renewal)
			}
		}
		r.SuccessJSON(page)
		return
	}
	outcomes := filled(query.Outcome)
	for _, o := range outcomes {
		if o != "collected" && o != "lost" && o != "open" {
			r.APIError(api.Coded(billing.CodeInvalidQuery, `outcome must be "collected", "lost" or "open"`).WithParam("outcome"))
			return
		}
	}
	now := r.Clock.Now()
	params := gen.ListRenewalsParams{
		MerchantID: mid, Now: now, EngineDeadlineSeconds: engineRenewalDeadline, SolanaDeadlineSeconds: solanaRenewalDeadline, Owners: filled(query.Owner), FirstOutcomes: filled(query.FirstOutcome), MissReasons: filled(query.MissReason), Outcomes: outcomes,
		PspID: idOf(query.PSPID), DueSince: timeutil.Instant(query.DueFrom), DueUntil: timeutil.Instant(query.DueTo),
	}
	if !query.SubscriptionID.IsZero() {
		params.SubscriptionIds = []uuid.UUID{query.SubscriptionID.UUID()}
	}
	limit, ok := keyset(r, query.PageRequest, &params.AfterAt, &params.AfterID)
	if !ok {
		return
	}
	params.RowLimit = pagination.Fetch(limit)
	rows, err := r.State.DB.ReadGen(r.Request.Context()).ListRenewals(r.Request.Context(), params)
	if err != nil {
		r.InternalError("renewals could not be listed", err)
		return
	}
	page := pagination.Cut(rows, limit, func(c gen.ListRenewalsRow) any { return pagination.TimeID{At: c.DueAt, ID: c.SubscriptionID} })
	out, err := pagination.MapErr(page, renewalToAPI)
	if err != nil {
		r.InternalError("failed to show renewals", err)
		return
	}
	r.SuccessJSON(out)
}

// GetRenewal reads one renewal with its attempts, oldest first.
//
//	GET /admin/renewals/{id}
func GetRenewal(r *httprequest.Request) {
	mid, ok := readScope(r)
	if !ok {
		return
	}
	id, err := billing.ParseRenewalID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid renewal id").WithParam("id"))
		return
	}
	ctx := r.Request.Context()
	q := r.State.DB.ReadGen(ctx)
	now := r.Clock.Now()
	rows, err := q.ListRenewals(ctx, gen.ListRenewalsParams{
		MerchantID: mid, SubscriptionIds: []uuid.UUID{id.Subscription.UUID()}, Dues: []time.Time{id.DueAt}, Now: now,
		EngineDeadlineSeconds: engineRenewalDeadline, SolanaDeadlineSeconds: solanaRenewalDeadline, RowLimit: 1,
	})
	if err != nil {
		r.InternalError("renewal could not be read", err)
		return
	}
	if len(rows) == 0 {
		r.ErrorCode(billing.CodeResourceNotFound, "renewal not found")
		return
	}
	attempts, err := q.ListRenewalAttempts(ctx, gen.ListRenewalAttemptsParams{MerchantID: mid, SubscriptionID: rows[0].SubscriptionID, DueAt: rows[0].DueAt})
	if err != nil {
		r.InternalError("renewal attempts could not be read", err)
		return
	}
	out, err := renewalToAPI(rows[0])
	if err != nil {
		r.InternalError("failed to show the renewal", err)
		return
	}
	out.Attempts = make([]billing.PaymentAttempt, 0, len(attempts))
	for _, a := range attempts {
		attempt, err := paymentAttemptToAPI(a)
		if err != nil {
			r.InternalError("failed to show the renewal", err)
			return
		}
		out.Attempts = append(out.Attempts, attempt)
	}
	r.JSON(http.StatusOK, out)
}

func readScope(r *httprequest.Request) (uuid.UUID, bool) {
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeInternalError, "payment attempts unavailable")
		return uuid.Nil, false
	}
	mid, err := merchant.Require(r.Request.Context())
	if err != nil {
		r.InternalError("payment attempts unavailable", err)
		return uuid.Nil, false
	}
	return mid.UUID(), true
}

// paymentAttemptToAPI is an attempt on the wire. One that names no currency
// charged nothing.
func paymentAttemptToAPI(a gen.BillingPaymentAttempt) (billing.PaymentAttempt, error) {
	amount := catalog.Decimal("0")
	if a.Currency != nil {
		var err error
		if amount, err = moneyutil.FormatMoney(a.Amount, *a.Currency); err != nil {
			return billing.PaymentAttempt{}, err
		}
	} else if a.Amount != 0 {
		return billing.PaymentAttempt{}, fmt.Errorf("payment attempt %s has an amount and no currency", a.ID)
	}
	out := billing.PaymentAttempt{
		ID: billing.PaymentAttemptID(a.ID), Kind: a.Kind, Owner: a.Owner, CardEntry: a.CardEntry,
		Source: a.Source, ObservedVia: a.ObservedVia, Outcome: billing.AttemptOutcome(a.Outcome), DeclineCause: billing.DeclineCause(normalize.FromPtr(a.DeclineCause)), Reason: billing.DeclineReason(normalize.FromPtr(a.Reason)),
		Action: normalize.FromPtr(a.Action), ResponseCode: normalize.FromPtr(a.ResponseCode), ResponseText: normalize.FromPtr(a.ResponseText),
		IssuerCode: normalize.FromPtr(a.IssuerCode), IssuerText: normalize.FromPtr(a.IssuerText), AdviceCode: normalize.FromPtr(a.AdviceCode), NetworkAdviceCode: normalize.FromPtr(a.NetworkAdviceCode), AVSResult: normalize.FromPtr(a.AvsResult),
		CVVResult: normalize.FromPtr(a.CvvResult), Card: models.CardFromColumns(a.CardBrand, a.CardLast4, nil, nil).Details(),
		CardBIN: normalize.FromPtr(a.CardBin), TokenType: normalize.FromPtr(a.TokenType), TransactionID: normalize.FromPtr(a.TransactionID),
		Rail: billing.Rail(a.Rail), PSPID: billing.PSPID(a.PspID), CustomerID: billing.CustomerID(a.CustomerID), Amount: amount, Currency: catalog.Currency(normalize.FromPtr(a.Currency)),
		AttemptedAt: a.AttemptedAt,
	}
	if a.InvoiceID != nil {
		id := billing.InvoiceID(*a.InvoiceID)
		out.InvoiceID = &id
	}
	out.RenewalDueAt = a.RenewalDueAt
	if a.SubscriptionID != nil {
		id := billing.SubscriptionID(*a.SubscriptionID)
		out.SubscriptionID = &id
	}
	if a.PaymentMethodID != nil {
		id := billing.PaymentMethodID(*a.PaymentMethodID)
		out.PaymentMethodID = &id
	}
	if a.PaymentID != nil {
		id := billing.PaymentID(*a.PaymentID)
		out.PaymentID = &id
	}
	if a.MandateID != nil {
		id := billing.MandateID(*a.MandateID)
		out.MandateID = &id
	}
	out.SentInitialTransactionID = normalize.FromPtr(a.SentInitialTransactionID)
	out.FailoverGroupID = a.FailoverGroupID
	out.AttemptIndex = int(a.AttemptIndex)
	if a.FailoverFromAttemptID != nil {
		id := billing.PaymentAttemptID(*a.FailoverFromAttemptID)
		out.FailoverFromAttemptID = &id
	}
	out.OutcomeCertainty = billing.AttemptCertainty(a.OutcomeCertainty)
	return out, nil
}

func renewalToAPI(c gen.ListRenewalsRow) (billing.Renewal, error) {
	amount, err := moneyutil.FormatMoney(c.Amount, c.Currency)
	if err != nil {
		return billing.Renewal{}, err
	}
	out := billing.Renewal{
		ID: billing.NewRenewalID(billing.SubscriptionID(c.SubscriptionID), c.DueAt), SubscriptionID: billing.SubscriptionID(c.SubscriptionID),
		CustomerID: billing.CustomerID(c.CustomerID), PSPID: billing.PSPID(c.PspID), Rail: billing.Rail(c.Rail), Owner: c.Owner, DueAt: c.DueAt, Amount: amount,
		Currency: catalog.Currency(c.Currency), FirstOutcome: c.FirstOutcome, MissedAt: c.MissedAt, MissReason: normalize.FromPtr(c.MissReason),
		CollectedAt: c.WonAt, RecoveredBy: c.RecoveredBy, ClosesAt: c.ClosedAt, Outcome: c.Outcome,
	}
	return out, nil
}

// filled is a comma-separated filter's values without empty ones; nil
// when none.
func filled[T ~string](values []T) []string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, string(v))
		}
	}
	return out
}

// idOf is a typed id's UUID, nil when zero.
func idOf(id interface{ UUID() uuid.UUID }) *uuid.UUID {
	u := id.UUID()
	if u == uuid.Nil {
		return nil
	}
	return &u
}

// keyset reads the (time, id) cursor of page into the query's nullable
// arguments, and answers its limit.
func keyset(r *httprequest.Request, page billing.PageRequest, afterAt **time.Time, afterID **uuid.UUID) (int, bool) {
	var err error
	if *afterAt, *afterID, err = pagination.After(page.Cursor); err != nil {
		writeRefusal(r, err, "invalid cursor")
		return 0, false
	}
	return page.Limit, true
}
