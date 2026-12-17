package handlers

import (
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
)

type SolanaPayGetResponse struct {
	Label string `json:"label"`
	Icon  string `json:"icon"`
}

type SolanaPayPostRequest struct {
	Account string `json:"account" binding:"required"`
}

type SolanaPayPostResponse struct {
	Transaction string `json:"transaction"`
	Message     string `json:"message,omitempty"`
}

// solanaInvoiceID is the invoice a wallet's request names, "" after answering.
func solanaInvoiceID(r *httprequest.Request) (billing.InvoiceID, bool) {
	id, err := billing.ParseInvoiceID(strings.TrimSpace(r.Param("id")))
	if err != nil || id.IsZero() {
		r.ErrorCode(billing.CodeResourceNotFound, "invoice not found")
		return billing.InvoiceID{}, false
	}
	if r.State.Collector == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "solana pay unavailable")
		return billing.InvoiceID{}, false
	}
	return id, true
}

// GetInvoiceSolanaPay handles GET /v1/invoices/{id}/solana-pay: what a wallet
// shows before it asks for the invoice's transaction.
func GetInvoiceSolanaPay(r *httprequest.Request) {
	id, ok := solanaInvoiceID(r)
	if !ok {
		return
	}
	items, err := r.State.Collector.InvoiceSolanaLabel(r.Request.Context(), id.UUID())
	answerSolanaPayLabel(r, items, err)
}

func GetCheckoutSolanaPay(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	if r.State.Collector == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "solana pay unavailable")
		return
	}
	items, err := r.State.Collector.CheckoutSolanaLabel(r.Request.Context(), id)
	answerSolanaPayLabel(r, items, err)
}

func answerSolanaPayLabel(r *httprequest.Request, items string, err error) {
	if err != nil {
		writeRefusal(r, err, "solana pay request failed")
		return
	}
	label, icon := "Payment", ""
	if r.State.DB != nil {
		if cfg, _, err := merchantconfig.NewStore(r.State.DB).Get(r.Request.Context()); err == nil {
			if name := strings.TrimSpace(cfg.Profile.DisplayName); name != "" {
				label = name
			}
			icon = strings.TrimSpace(cfg.Profile.LogoURL)
		}
	}
	if items != "" {
		label = items
	}
	r.SuccessJSON(&SolanaPayGetResponse{Label: label, Icon: icon})
}

// PostInvoiceSolanaPay handles POST /v1/invoices/{id}/solana-pay: the wallet's
// account in, the invoice's transaction out.
func PostInvoiceSolanaPay(r *httprequest.Request) {
	id, ok := solanaInvoiceID(r)
	if !ok {
		return
	}
	postSolanaPay(r, func(account string) (*solanamodule.PayTransactionResponse, error) {
		return r.State.Collector.BuildInvoiceSolanaTransaction(r.Request.Context(), id.UUID(), account)
	})
}

func PostCheckoutSolanaPay(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	if r.State.Collector == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "solana pay unavailable")
		return
	}
	postSolanaPay(r, func(account string) (*solanamodule.PayTransactionResponse, error) {
		return r.State.Collector.BuildCheckoutSolanaTransaction(r.Request.Context(), id, account)
	})
}

func postSolanaPay(r *httprequest.Request, build func(string) (*solanamodule.PayTransactionResponse, error)) {
	var req SolanaPayPostRequest
	if !r.BindJSON(&req) {
		return
	}
	if strings.TrimSpace(req.Account) == "" {
		r.APIError(api.Coded(billing.CodeInvalidParam, "account is required").WithParam("account"))
		return
	}
	resp, err := build(req.Account)
	if err != nil {
		writeRefusal(r, err, "solana pay request failed")
		return
	}
	r.SuccessJSON(&SolanaPayPostResponse{Transaction: resp.TransactionBase64, Message: resp.Message})
}
