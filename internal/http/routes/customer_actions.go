package routes

// mappedCustomerOperations explicitly classifies the customer operations a
// host may mount with its authenticated customer mapping.
var mappedCustomerOperations = []struct {
	key       string
	sensitive bool
}{
	{"GET /v1/me/config", false},
	{"GET /v1/me/payments", false},
	{"GET /v1/me/entitlements", false},
	{"GET /v1/me/subscriptions/{id}", false},
	{"POST /v1/me/subscriptions/{id}/cancel", true},
	{"POST /v1/me/subscriptions/{id}/resume", true},
	{"PUT /v1/me/subscriptions/{id}/payment-method", true},
	{"GET /v1/me/payment-methods", false},
	{"POST /v1/me/payment-methods", true},
	{"POST /v1/me/payment-methods/{id}/confirm", true},
	{"DELETE /v1/me/payment-methods/{id}", true},
	{"GET /v1/me/checkout-sessions", false},
	{"GET /v1/me/checkout-sessions/{id}", false},
	{"PATCH /v1/me/checkout-sessions/{id}", true},
	{"PATCH /v1/me/checkout-sessions/draft", true},
	{"GET /v1/me/checkout-sessions/{id}/payment-intent", false},
	{"POST /v1/me/checkout-sessions/preview", false},
	{"POST /v1/me/checkout-sessions/{id}/pay", true},
	{"POST /v1/me/checkout-sessions/{id}/confirm", true},
	{"POST /v1/me/checkout-sessions/{id}/expire", true},
	{"GET /v1/me/invoices/{id}", false},
	{"GET /v1/me/invoices/{id}/payment-intent", false},
	{"POST /v1/me/invoices/{id}/pay", true},
	{"POST /v1/me/invoices/{id}/confirm", true},
	{"GET /v1/me/mandates", false},
	{"POST /v1/me/mandates/{id}/reconsent", true},
	{"POST /v1/me/mandates/{id}/revoke", true},
	{"GET /v1/me/addresses", false},
	{"POST /v1/me/addresses", true},
	{"GET /v1/me/addresses/{id}", false},
	{"PATCH /v1/me/addresses/{id}", true},
	{"DELETE /v1/me/addresses/{id}", true},
	{"PUT /v1/me/addresses/{id}/default", true},
	{"POST /v1/me/discounts/claim", false},
	{"GET /v1/me/discounts", false},
}

func mappedCustomerOperation(key string) (sensitive, allowed bool) {
	if key == "GET /v1/me/invoices" || key == "GET /v1/me/subscriptions" {
		return false, true
	}
	for _, operation := range mappedCustomerOperations {
		if operation.key == key {
			return operation.sensitive, true
		}
	}
	return false, false
}
