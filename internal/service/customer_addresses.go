package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var (
	errAddressNotFound      = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Saved address not found.")
	errAddressLimitExceeded = apperr.New(http.StatusConflict, billing.CodeAddressLimitExceeded, fmt.Sprintf("Customer cannot store more than %d saved addresses.", billing.MaxCustomerAddresses))
	addressCountryPattern   = regexp.MustCompile(`^[A-Z]{2}$`)
)

// ListCustomerAddresses returns all saved addresses for customer in creation
// order. Each item's Default flag reports whether it is default_address_id.
func (s *Service) ListCustomerAddresses(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAddress], error) {
	if customer.IsZero() {
		return billing.ListPage[billing.CustomerAddress]{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, "customer_id is required").WithParam("customer_id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.CustomerAddress]{}, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.CustomerAddress]{}, err
	}
	q := s.rt.DB.Gen(ctx)
	defaultID, err := q.GetCustomerDefaultAddressID(ctx, gen.GetCustomerDefaultAddressIDParams{
		MerchantID: mid.UUID(),
		CustomerID: customer.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.ListPage[billing.CustomerAddress]{Items: []billing.CustomerAddress{}}, nil
	}
	if err != nil {
		return billing.ListPage[billing.CustomerAddress]{}, err
	}
	rows, err := q.ListCustomerAddresses(ctx, gen.ListCustomerAddressesParams{
		MerchantID: mid.UUID(),
		CustomerID: customer.UUID(),
	})
	if err != nil {
		return billing.ListPage[billing.CustomerAddress]{}, err
	}
	items := make([]billing.CustomerAddress, len(rows))
	for i, row := range rows {
		addr, err := wireCustomerAddress(row, defaultID)
		if err != nil {
			return billing.ListPage[billing.CustomerAddress]{}, err
		}
		items[i] = addr
	}
	return billing.ListPage[billing.CustomerAddress]{Items: items}, nil
}

// GetCustomerAddress reads one saved address belonging to customer.
func (s *Service) GetCustomerAddress(ctx context.Context, customer billing.CustomerID, id billing.AddressID) (*billing.CustomerAddress, error) {
	if customer.IsZero() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, "customer_id is required").WithParam("customer_id")
	}
	if id.IsZero() {
		return nil, errAddressNotFound
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.rt.DB.Gen(ctx)
	row, err := q.GetCustomerAddress(ctx, gen.GetCustomerAddressParams{
		MerchantID: mid.UUID(),
		CustomerID: customer.UUID(),
		ID:         id.UUID(),
	})
	if db.IsNotFound(err) {
		return nil, errAddressNotFound
	}
	if err != nil {
		return nil, err
	}
	defaultID, err := q.GetCustomerDefaultAddressID(ctx, gen.GetCustomerDefaultAddressIDParams{
		MerchantID: mid.UUID(),
		CustomerID: customer.UUID(),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	out, err := wireCustomerAddress(row, defaultID)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateCustomerAddress saves a new postal/shipping address for customer.
// Automatically sets default_address_id when this is the customer's first
// address or when params.SetDefault is true.
func (s *Service) CreateCustomerAddress(ctx context.Context, customer billing.CustomerID, p billing.CreateCustomerAddressParams) (*billing.CustomerAddress, error) {
	if customer.IsZero() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, "customer_id is required").WithParam("customer_id")
	}
	norm, err := validateCreateCustomerAddress(p)
	if err != nil {
		return nil, err
	}
	addrJSON, err := json.Marshal(norm.address)
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var created gen.BillingCustomerAddress
	var defaultID *uuid.UUID
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), customer.UUID()); err != nil {
			return err
		}
		currentDefault, err := q.LockCustomerForAddressWrite(ctx, gen.LockCustomerForAddressWriteParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
		})
		if err != nil {
			return err
		}
		count, err := q.CountCustomerAddresses(ctx, gen.CountCustomerAddressesParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
		})
		if err != nil {
			return err
		}
		if count >= billing.MaxCustomerAddresses {
			return errAddressLimitExceeded
		}
		row, err := q.CreateCustomerAddress(ctx, gen.CreateCustomerAddressParams{
			MerchantID:    mid.UUID(),
			ID:            uuidutil.NewV7(),
			CustomerID:    customer.UUID(),
			Label:         norm.label,
			RecipientName: norm.recipientName,
			Phone:         norm.phone,
			Address:       addrJSON,
			Now:           s.now(),
		})
		if err != nil {
			return err
		}
		defaultID = currentDefault
		if count == 0 || p.SetDefault {
			id := row.ID
			if err := q.SetCustomerDefaultAddress(ctx, gen.SetCustomerDefaultAddressParams{
				MerchantID: mid.UUID(),
				CustomerID: customer.UUID(),
				AddressID:  &id,
			}); err != nil {
				return err
			}
			defaultID = &id
		}
		created = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	out, err := wireCustomerAddress(created, defaultID)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateCustomerAddress updates an existing saved address belonging to customer.
func (s *Service) UpdateCustomerAddress(ctx context.Context, customer billing.CustomerID, id billing.AddressID, p billing.UpdateCustomerAddressParams) (*billing.CustomerAddress, error) {
	if customer.IsZero() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, "customer_id is required").WithParam("customer_id")
	}
	if id.IsZero() {
		return nil, errAddressNotFound
	}
	upd, err := validateUpdateCustomerAddress(p)
	if err != nil {
		return nil, err
	}
	var addrJSON []byte
	if upd.setAddress {
		addrJSON, err = json.Marshal(upd.address)
		if err != nil {
			return nil, err
		}
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var updated gen.BillingCustomerAddress
	var defaultID *uuid.UUID
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		currentDefault, err := q.LockCustomerForAddressWrite(ctx, gen.LockCustomerForAddressWriteParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
		})
		if db.IsNotFound(err) {
			return errAddressNotFound
		}
		if err != nil {
			return err
		}
		row, err := q.UpdateCustomerAddress(ctx, gen.UpdateCustomerAddressParams{
			MerchantID:       mid.UUID(),
			CustomerID:       customer.UUID(),
			ID:               id.UUID(),
			SetLabel:         upd.setLabel,
			Label:            upd.label,
			SetRecipientName: upd.setRecipientName,
			RecipientName:    upd.recipientName,
			SetPhone:         upd.setPhone,
			Phone:            upd.phone,
			SetAddress:       upd.setAddress,
			Address:          addrJSON,
			Now:              s.now(),
		})
		if db.IsNotFound(err) {
			return errAddressNotFound
		}
		if err != nil {
			return err
		}
		defaultID = currentDefault
		if p.SetDefault != nil {
			addrUUID := row.ID
			if *p.SetDefault {
				if err := q.SetCustomerDefaultAddress(ctx, gen.SetCustomerDefaultAddressParams{
					MerchantID: mid.UUID(),
					CustomerID: customer.UUID(),
					AddressID:  &addrUUID,
				}); err != nil {
					return err
				}
				defaultID = &addrUUID
			} else if currentDefault != nil && *currentDefault == addrUUID {
				if err := q.ClearCustomerDefaultAddressIfMatches(ctx, gen.ClearCustomerDefaultAddressIfMatchesParams{
					MerchantID: mid.UUID(),
					CustomerID: customer.UUID(),
					AddressID:  addrUUID,
				}); err != nil {
					return err
				}
				defaultID = nil
			}
		}
		updated = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	out, err := wireCustomerAddress(updated, defaultID)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteCustomerAddress deletes a saved address belonging to customer. Deleting
// the default address clears billing.customers.default_address_id cleanly.
func (s *Service) DeleteCustomerAddress(ctx context.Context, customer billing.CustomerID, id billing.AddressID) (*billing.DeleteResult, error) {
	if customer.IsZero() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, "customer_id is required").WithParam("customer_id")
	}
	if id.IsZero() {
		return nil, errAddressNotFound
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.LockCustomerForAddressWrite(ctx, gen.LockCustomerForAddressWriteParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
		}); err != nil {
			if db.IsNotFound(err) {
				return errAddressNotFound
			}
			return err
		}
		if _, err := q.DeleteCustomerAddress(ctx, gen.DeleteCustomerAddressParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
			ID:         id.UUID(),
		}); err != nil {
			if db.IsNotFound(err) {
				return errAddressNotFound
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
}

// SetDefaultCustomerAddress promotes an existing saved address to be the
// customer's default_address_id.
func (s *Service) SetDefaultCustomerAddress(ctx context.Context, customer billing.CustomerID, id billing.AddressID) (*billing.CustomerAddress, error) {
	if customer.IsZero() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, "customer_id is required").WithParam("customer_id")
	}
	if id.IsZero() {
		return nil, errAddressNotFound
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var row gen.BillingCustomerAddress
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.LockCustomerForAddressWrite(ctx, gen.LockCustomerForAddressWriteParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
		}); err != nil {
			if db.IsNotFound(err) {
				return errAddressNotFound
			}
			return err
		}
		got, err := q.GetCustomerAddress(ctx, gen.GetCustomerAddressParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
			ID:         id.UUID(),
		})
		if db.IsNotFound(err) {
			return errAddressNotFound
		}
		if err != nil {
			return err
		}
		addrUUID := got.ID
		if err := q.SetCustomerDefaultAddress(ctx, gen.SetCustomerDefaultAddressParams{
			MerchantID: mid.UUID(),
			CustomerID: customer.UUID(),
			AddressID:  &addrUUID,
		}); err != nil {
			return err
		}
		row = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	addrUUID := row.ID
	out, err := wireCustomerAddress(row, &addrUUID)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

type normalizedCreateAddress struct {
	label         *string
	recipientName string
	phone         *string
	address       billing.PostalAddress
}

type normalizedUpdateAddress struct {
	setLabel         bool
	label            *string
	setRecipientName bool
	recipientName    string
	setPhone         bool
	phone            *string
	setAddress       bool
	address          billing.PostalAddress
}

func validateCreateCustomerAddress(p billing.CreateCustomerAddressParams) (normalizedCreateAddress, error) {
	recipient, err := cleanAddressText(p.RecipientName, "recipient_name", 200, false)
	if err != nil {
		return normalizedCreateAddress{}, err
	}
	if recipient == "" {
		return normalizedCreateAddress{}, apperr.Invalidf("recipient_name is required").WithParam("recipient_name")
	}
	var label *string
	if p.Label != nil {
		v, err := cleanAddressText(*p.Label, "label", 80, false)
		if err != nil {
			return normalizedCreateAddress{}, err
		}
		if v != "" {
			label = &v
		}
	}
	var phone *string
	if p.Phone != nil {
		v, err := cleanAddressText(*p.Phone, "phone", 32, true)
		if err != nil {
			return normalizedCreateAddress{}, err
		}
		if v != "" {
			phone = &v
		}
	}
	addr, err := validatePostalAddress(p.Address)
	if err != nil {
		return normalizedCreateAddress{}, err
	}
	return normalizedCreateAddress{
		label:         label,
		recipientName: recipient,
		phone:         phone,
		address:       addr,
	}, nil
}

func validateUpdateCustomerAddress(p billing.UpdateCustomerAddressParams) (normalizedUpdateAddress, error) {
	if !p.Label.Set && p.RecipientName == nil && !p.Phone.Set && p.Address == nil && p.SetDefault == nil {
		return normalizedUpdateAddress{}, apperr.Invalidf("at least one field must be provided")
	}
	var out normalizedUpdateAddress
	if p.Label.Set {
		out.setLabel = true
		if !p.Label.Null {
			v, err := cleanAddressText(p.Label.Value, "label", 80, false)
			if err != nil {
				return normalizedUpdateAddress{}, err
			}
			if v != "" {
				out.label = &v
			}
		}
	}
	if p.RecipientName != nil {
		v, err := cleanAddressText(*p.RecipientName, "recipient_name", 200, false)
		if err != nil {
			return normalizedUpdateAddress{}, err
		}
		if v == "" {
			return normalizedUpdateAddress{}, apperr.Invalidf("recipient_name must not be blank").WithParam("recipient_name")
		}
		out.setRecipientName = true
		out.recipientName = v
	}
	if p.Phone.Set {
		out.setPhone = true
		if !p.Phone.Null {
			v, err := cleanAddressText(p.Phone.Value, "phone", 32, true)
			if err != nil {
				return normalizedUpdateAddress{}, err
			}
			if v != "" {
				out.phone = &v
			}
		}
	}
	if p.Address != nil {
		addr, err := validatePostalAddress(*p.Address)
		if err != nil {
			return normalizedUpdateAddress{}, err
		}
		out.setAddress = true
		out.address = addr
	}
	return out, nil
}

func validatePostalAddress(in billing.PostalAddress) (billing.PostalAddress, error) {
	line1, err := cleanAddressText(in.Line1, "address.line1", 256, false)
	if err != nil {
		return billing.PostalAddress{}, err
	}
	if line1 == "" {
		return billing.PostalAddress{}, apperr.Invalidf("address.line1 is required").WithParam("address.line1")
	}
	line2, err := cleanAddressText(in.Line2, "address.line2", 256, false)
	if err != nil {
		return billing.PostalAddress{}, err
	}
	city, err := cleanAddressText(in.City, "address.city", 128, false)
	if err != nil {
		return billing.PostalAddress{}, err
	}
	state, err := cleanAddressText(in.State, "address.state", 64, false)
	if err != nil {
		return billing.PostalAddress{}, err
	}
	postal, err := cleanAddressText(in.PostalCode, "address.postal_code", 32, false)
	if err != nil {
		return billing.PostalAddress{}, err
	}
	country := strings.ToUpper(strings.TrimSpace(in.Country))
	if !addressCountryPattern.MatchString(country) {
		return billing.PostalAddress{}, apperr.Invalidf("address.country must be a 2-letter ISO 3166-1 alpha-2 code").WithParam("address.country")
	}
	return billing.PostalAddress{
		Line1:      line1,
		Line2:      line2,
		City:       city,
		State:      state,
		PostalCode: postal,
		Country:    country,
	}, nil
}

func cleanAddressText(raw, param string, maxBytes int, isPhone bool) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", apperr.Invalidf("%s must be valid UTF-8 without NUL bytes", param).WithParam(param)
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxBytes {
		return "", apperr.Invalidf("%s must be at most %d bytes", param, maxBytes).WithParam(param)
	}
	if trimmed != "" {
		hasPAN := false
		if isPhone {
			hasPAN = cardguard.ContainsPhonePAN(trimmed)
		} else {
			hasPAN = cardguard.ContainsPAN(trimmed)
		}
		if hasPAN {
			return "", apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, fmt.Sprintf("%s must not contain a card number", param)).WithParam(param)
		}
	}
	return trimmed, nil
}

func wireCustomerAddress(row gen.BillingCustomerAddress, defaultID *uuid.UUID) (billing.CustomerAddress, error) {
	var addr billing.PostalAddress
	if err := json.Unmarshal(row.Address, &addr); err != nil {
		return billing.CustomerAddress{}, err
	}
	return billing.CustomerAddress{
		ID:            billing.AddressID(row.ID),
		CustomerID:    billing.CustomerID(row.CustomerID),
		Label:         row.Label,
		RecipientName: row.RecipientName,
		Phone:         row.Phone,
		Address:       addr,
		Default:       defaultID != nil && *defaultID == row.ID,
		CreatedAt:     row.CreatedAt.UTC(),
		UpdatedAt:     row.UpdatedAt.UTC(),
	}, nil
}
