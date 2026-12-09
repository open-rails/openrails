package hyperswitch

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// CheckDeleteContract verifies that the authenticated HyperSwitch deployment
// advertises the qualified native-vault erasure contract.
func (c *Client) CheckDeleteContract(ctx context.Context) error {
	var contract proxyContract
	if err := c.call(ctx, http.MethodGet, "/v2/proxy", nil, &contract); err != nil {
		return ErrUnavailable
	}
	// Deletion must remain available when the operator disables money routes.
	// It depends on the authenticated native-vault capability, not their list.
	if contract.Contract != "openrails-nmi-form-v2" || contract.NativeVaultDeleteContract != "openrails-native-vault-delete-v1" {
		return ErrUnavailable
	}
	return nil
}

// DeleteMethod completes one exact native-vault deletion. Returns ErrNotFound
// when the vendor reports the payment method is already absent (404), which
// callers treat as verified absent after confirming the native-vault delete
// contract. External vaults and network-token copies have no qualified erasure
// contract.
func (c *Client) DeleteMethod(ctx context.Context, id string) error {
	if !safeIdentifier(id) {
		return ErrBinding
	}
	if c.readOnly {
		return ErrReadOnly
	}
	if err := c.CheckDeleteContract(ctx); err != nil {
		return err
	}
	var deleted struct {
		ID string `json:"id"`
	}
	if err := c.call(ctx, http.MethodDelete, "/v2/payment-methods/"+url.PathEscape(id), nil, &deleted); err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrNotFound
		}
		return ErrUnknown
	}
	if deleted.ID != id {
		return ErrUnknown
	}
	return nil
}
