package ccbill

import "github.com/open-rails/openrails/internal/rails"

type CCBillWebhookEventType = string

type CCBillWebhookEvent struct {
	EventType CCBillWebhookEventType
	EventBody []byte
	Version   string // Detected or provided webhook version
}

type CCBillCommonFields struct {
	ClientAccnum   rails.Stringish `json:"clientAccnum" validate:"required"`
	ClientSubacc   string          `json:"clientSubacc" validate:"required"`
	SubscriptionID string          `json:"subscriptionId" validate:"required"`
	Timestamp      string          `json:"timestamp" validate:"required"`
}

// CCBillNewSaleSuccessEvent represents official CCBill NewSaleSuccess webhook v8 (April 2025)
type CCBillNewSaleSuccessEvent struct {
	// Core transaction fields
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	TransactionID  string `json:"transactionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Customer information
	FirstName   string `json:"firstName"`
	LastName    string `json:"lastName"`
	Address1    string `json:"address1"`
	City        string `json:"city"`
	State       string `json:"state"`
	Country     string `json:"country"`
	PostalCode  string `json:"postalCode"`
	Email       string `json:"email" validate:"required,email"`
	PhoneNumber string `json:"phoneNumber"`
	IPAddress   string `json:"ipAddress"`
	Username    string `json:"username"`
	Password    string `json:"password"`

	// Product information
	FlexID                    string `json:"flexId"`
	ProductDesc               string `json:"productDesc"`
	PriceDescription          string `json:"priceDescription"`
	RecurringPriceDescription string `json:"recurringPriceDescription"`

	// Pricing information
	BilledInitialPrice         string          `json:"billedInitialPrice"`
	BilledRecurringPrice       string          `json:"billedRecurringPrice"`
	BilledCurrencyCode         rails.Stringish `json:"billedCurrencyCode"`
	SubscriptionInitialPrice   string          `json:"subscriptionInitialPrice"`
	SubscriptionRecurringPrice string          `json:"subscriptionRecurringPrice"`
	SubscriptionCurrencyCode   rails.Stringish `json:"subscriptionCurrencyCode"`
	AccountingInitialPrice     string          `json:"accountingInitialPrice"`
	AccountingRecurringPrice   string          `json:"accountingRecurringPrice"`
	AccountingCurrencyCode     rails.Stringish `json:"accountingCurrencyCode"`

	// Subscription details
	InitialPeriod      rails.Stringish `json:"initialPeriod"`
	RecurringPeriod    rails.Stringish `json:"recurringPeriod"`
	Rebills            rails.Stringish `json:"rebills"`
	NextRenewalDate    string          `json:"nextRenewalDate"`
	SubscriptionTypeID string          `json:"subscriptionTypeId"`

	// Payment information
	PaymentType    string `json:"paymentType"`
	CardType       string `json:"cardType"`
	Bin            string `json:"bin"`
	PrePaid        string `json:"prePaid"`
	Last4          string `json:"last4"`
	ExpDate        string `json:"expDate"`
	AVSResponse    string `json:"avsResponse"`
	CVV2Response   string `json:"cvv2Response"`
	PaymentAccount string `json:"paymentAccount"`
	ThreeDSecure   string `json:"threeDSecure"`
	CardSubType    string `json:"cardSubType"`

	// Additional fields
	ReservationID                  string          `json:"reservationId"`
	DynamicPricingValidationDigest string          `json:"dynamicPricingValidationDigest"`
	AffiliateSystem                string          `json:"affiliateSystem"`
	ReferringURL                   string          `json:"referringUrl"`
	LifeTimeSubscription           rails.Stringish `json:"lifeTimeSubscription"`
	LifeTimePrice                  string          `json:"lifeTimePrice"`
}

// CCBillUpgradeSuccessEvent represents official CCBill UpgradeSuccess webhook v5 (April 2025)
// Contains all NewSaleSuccess v8 fields plus upgrade-specific fields
type CCBillUpgradeSuccessEvent struct {
	// Core transaction fields
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	TransactionID  string `json:"transactionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Customer information
	FirstName   string `json:"firstName"`
	LastName    string `json:"lastName"`
	Address1    string `json:"address1"`
	City        string `json:"city"`
	State       string `json:"state"`
	Country     string `json:"country"`
	PostalCode  string `json:"postalCode"`
	Email       string `json:"email"`
	PhoneNumber string `json:"phoneNumber"`
	IPAddress   string `json:"ipAddress"`

	// Account and form information
	ReservationID string `json:"reservationId"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	FlexID        string `json:"flexId"`

	// Product information
	ProductDesc               string `json:"productDesc"`
	PriceDescription          string `json:"priceDescription"`
	RecurringPriceDescription string `json:"recurringPriceDescription"`

	// Billing information
	BilledInitialPrice   string          `json:"billedInitialPrice"`
	BilledRecurringPrice string          `json:"billedRecurringPrice"`
	BilledCurrencyCode   rails.Stringish `json:"billedCurrencyCode"`

	// Subscription information
	SubscriptionInitialPrice   string          `json:"subscriptionInitialPrice"`
	SubscriptionRecurringPrice string          `json:"subscriptionRecurringPrice"`
	SubscriptionCurrencyCode   rails.Stringish `json:"subscriptionCurrencyCode"`

	// Accounting information
	AccountingInitialPrice   rails.Stringish `json:"accountingInitialPrice"`
	AccountingRecurringPrice rails.Stringish `json:"accountingRecurringPrice"`
	AccountingCurrencyCode   rails.Stringish `json:"accountingCurrencyCode"`

	// Subscription terms
	InitialPeriod      rails.Stringish `json:"initialPeriod"`
	RecurringPeriod    rails.Stringish `json:"recurringPeriod"`
	Rebills            rails.Stringish `json:"rebills"`
	NextRenewalDate    string          `json:"nextRenewalDate"`
	SubscriptionTypeID string          `json:"subscriptionTypeId"`

	// Security and validation
	DynamicPricingValidationDigest string `json:"dynamicPricingValidationDigest"`

	// Payment information
	PaymentType    string `json:"paymentType"`
	CardType       string `json:"cardType"`
	Bin            string `json:"bin"`
	PrePaid        string `json:"prePaid"`
	Last4          string `json:"last4"`
	ExpDate        string `json:"expDate"`
	AVSResponse    string `json:"avsResponse"`
	CVV2Response   string `json:"cvv2Response"`
	PaymentAccount string `json:"paymentAccount"`
	ThreeDSecure   string `json:"threeDSecure"`
	CardSubType    string `json:"cardSubType"`

	// Additional information
	AffiliateSystem      string          `json:"affiliateSystem"`
	ReferringURL         string          `json:"referringUrl"`
	LifeTimeSubscription rails.Stringish `json:"lifeTimeSubscription"`
	LifeTimePrice        string          `json:"lifeTimePrice"`

	// -------- UpgradeSuccess-only fields (v5) --------
	OriginalSubscriptionID string          `json:"originalSubscriptionId"`
	OriginalClientAccnum   rails.Stringish `json:"originalClientAccnum"`
	OriginalClientSubacc   string          `json:"originalClientSubacc"`
	Source                 string          `json:"source"`            // FORM | API | PHONE
	SCAResponseStatus      string          `json:"scaResponseStatus"` // E | Y | N | A | U | R
}

// CCBillUpgradeFailureEvent represents official CCBill UpgradeFailure webhook v4 (April 2025)
// Contains all NewSaleFailure fields plus upgrade-specific fields
type CCBillUpgradeFailureEvent struct {
	// Core transaction fields
	TransactionID string `json:"transactionId" validate:"required"`
	ClientAccnum  string `json:"clientAccnum" validate:"required"`
	ClientSubacc  string `json:"clientSubacc" validate:"required"`
	Timestamp     string `json:"timestamp" validate:"required"`

	// Customer information
	FirstName   string `json:"firstName"`
	LastName    string `json:"lastName"`
	Address1    string `json:"address1"`
	City        string `json:"city"`
	State       string `json:"state"`
	Country     string `json:"country"`
	PostalCode  string `json:"postalCode"`
	Email       string `json:"email"`
	PhoneNumber string `json:"phoneNumber"`
	IPAddress   string `json:"ipAddress"`

	// Account and form information
	ReservationID string `json:"reservationId"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	FlexID        string `json:"flexId"`

	// Product information
	PriceDescription          string `json:"priceDescription"`
	RecurringPriceDescription string `json:"recurringPriceDescription"`

	// Billing information
	BilledInitialPrice   string          `json:"billedInitialPrice"`
	BilledRecurringPrice string          `json:"billedRecurringPrice"`
	BilledCurrencyCode   rails.Stringish `json:"billedCurrencyCode"`

	// Subscription information
	SubscriptionInitialPrice   string          `json:"subscriptionInitialPrice"`
	SubscriptionRecurringPrice string          `json:"subscriptionRecurringPrice"`
	SubscriptionCurrencyCode   rails.Stringish `json:"subscriptionCurrencyCode"`

	// Accounting information
	AccountingInitialPrice   string          `json:"accountingInitialPrice"`
	AccountingRecurringPrice string          `json:"accountingRecurringPrice"`
	AccountingCurrencyCode   rails.Stringish `json:"accountingCurrencyCode"`

	// Subscription terms
	InitialPeriod      rails.Stringish `json:"initialPeriod"`
	RecurringPeriod    rails.Stringish `json:"recurringPeriod"`
	Rebills            rails.Stringish `json:"rebills"`
	SubscriptionTypeID string          `json:"subscriptionTypeId"`

	// Security and validation
	DynamicPricingValidationDigest string `json:"dynamicPricingValidationDigest"`

	// Payment information
	PaymentType    string `json:"paymentType"`
	CardType       string `json:"cardType"`
	PrePaid        string `json:"prePaid"`
	AVSResponse    string `json:"avsResponse"`
	CVV2Response   string `json:"cvv2Response"`
	PaymentAccount string `json:"paymentAccount"`
	Last4          string `json:"last4"`
	ExpDate        string `json:"expDate"`
	ThreeDSecure   string `json:"threeDSecure"`

	// Additional information
	AffiliateSystem      string          `json:"affiliateSystem"`
	ReferringURL         string          `json:"referringUrl"`
	LifeTimeSubscription rails.Stringish `json:"lifeTimeSubscription"`
	LifeTimePrice        string          `json:"lifeTimePrice"`

	// Failure information
	FailureReason string `json:"failureReason"`
	FailureCode   string `json:"failureCode"`

	// -------- UpgradeFailure-specific fields (v4) --------
	OriginalSubscriptionID string                 `json:"originalSubscriptionId"`
	OriginalClientAccnum   rails.Stringish        `json:"originalClientAccnum"`
	OriginalClientSubacc   string                 `json:"originalClientSubacc"`
	Source                 string                 `json:"source"` // FORM | API | PHONE
	Bin                    rails.Stringish        `json:"bin"`
	SCAResponseStatus      string                 `json:"scaResponseStatus"` // E | Y | N | A | U | R
	CardSubType            string                 `json:"cardSubType"`       // v4 addition
	PassThrough            map[string]interface{} `json:"passThrough"`       // Custom pass-through data
}

// CCBillBillingDateChangeEvent represents official CCBill BillingDateChange webhook v2 (Feb 2025)
type CCBillBillingDateChangeEvent struct {
	// Core fields
	SubscriptionID  string `json:"subscriptionId" validate:"required"`
	ClientAccnum    string `json:"clientAccnum" validate:"required"`
	ClientSubacc    string `json:"clientSubacc" validate:"required"`
	Timestamp       string `json:"timestamp" validate:"required"`
	NextRenewalDate string `json:"nextRenewalDate" validate:"required"`
}

// CCBillCustomerDataUpdateEvent represents official CCBill CustomerDataUpdate webhook v5 (Feb 2025)
type CCBillCustomerDataUpdateEvent struct {
	// Core fields
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Customer information
	FirstName      string `json:"firstName"`
	LastName       string `json:"lastName"`
	PaymentAccount string `json:"paymentAccount"`
	Address1       string `json:"address1"`
	City           string `json:"city"`
	State          string `json:"state"`
	Country        string `json:"country"`
	PostalCode     string `json:"postalCode"`
	Email          string `json:"email"`
	PhoneNumber    string `json:"phoneNumber"`
	IPAddress      string `json:"ipAddress"`
	ReservationID  string `json:"reservationId"`
	Username       string `json:"username"`
	Password       string `json:"password"`

	// Payment information
	PaymentType string          `json:"paymentType"`
	CardType    string          `json:"cardType"`
	Bin         rails.Stringish `json:"bin"`
	ExpDate     string          `json:"expDate"`
}

// CCBillUserReactivationEvent represents official CCBill UserReactivation webhook v2 (Feb 2025)
type CCBillUserReactivationEvent struct {
	// Core fields
	SubscriptionID  string `json:"subscriptionId" validate:"required"`
	TransactionID   string `json:"transactionId" validate:"required"`
	Price           string `json:"price" validate:"required"`
	ClientAccnum    string `json:"clientAccnum" validate:"required"`
	ClientSubacc    string `json:"clientSubacc" validate:"required"`
	Email           string `json:"email" validate:"required"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	NextRenewalDate string `json:"nextRenewalDate"`
}

// CCBillRenewalSuccessEvent represents official CCBill RenewalSuccess webhook v7
type CCBillRenewalSuccessEvent struct {
	// Core transaction fields
	TransactionID  string `json:"transactionId" validate:"required"`
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Billing information
	BilledAmount       string          `json:"billedAmount"`
	BilledCurrency     string          `json:"billedCurrency"`
	BilledCurrencyCode rails.Stringish `json:"billedCurrencyCode"`

	// Accounting information
	AccountingAmount       string          `json:"accountingAmount"`
	AccountingCurrency     string          `json:"accountingCurrency"`
	AccountingCurrencyCode rails.Stringish `json:"accountingCurrencyCode"`

	// Renewal information
	NextRenewalDate string `json:"nextRenewalDate"`
	RenewalDate     string `json:"renewalDate"`

	// Payment information
	CardType       string `json:"cardType"`
	PaymentAccount string `json:"paymentAccount"`
	PaymentType    string `json:"paymentType"`
	Last4          string `json:"last4"`
	ExpDate        string `json:"expDate"`
	CardSubType    string `json:"cardSubType"`
}

type CCBillCancellationEvent struct {
	CCBillCommonFields

	Reason string `json:"reason"`
	Source string `json:"source"`
}

type CCBillExpirationEvent struct {
	CCBillCommonFields
}

// CCBillRenewalFailureEvent represents official CCBill RenewalFailure webhook v5
type CCBillRenewalFailureEvent struct {
	// Core transaction fields
	TransactionID  string `json:"transactionId" validate:"required"`
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Failure information
	FailureReason string `json:"failureReason"`
	FailureCode   string `json:"failureCode"`
	NextRetryDate string `json:"nextRetryDate"`
	RenewalDate   string `json:"renewalDate"`

	// Payment information
	CardType    string `json:"cardType"`
	PaymentType string `json:"paymentType"`
	CardSubType string `json:"cardSubType"`
}

// CCBillNewSaleFailureEvent represents official CCBill NewSaleFailure webhook v5
type CCBillNewSaleFailureEvent struct {
	// Core transaction fields
	TransactionID string `json:"transactionId" validate:"required"`
	ClientAccnum  string `json:"clientAccnum" validate:"required"`
	ClientSubacc  string `json:"clientSubacc" validate:"required"`
	Timestamp     string `json:"timestamp" validate:"required"`

	// Customer information
	FirstName   string `json:"firstName"`
	LastName    string `json:"lastName"`
	Address1    string `json:"address1"`
	City        string `json:"city"`
	State       string `json:"state"`
	Country     string `json:"country"`
	PostalCode  string `json:"postalCode"`
	Email       string `json:"email" validate:"required,email"`
	PhoneNumber string `json:"phoneNumber"`
	IPAddress   string `json:"ipAddress"`
	Username    string `json:"username"`
	Password    string `json:"password"`

	// Product information
	FlexID                    string `json:"flexId"`
	PriceDescription          string `json:"priceDescription"`
	RecurringPriceDescription string `json:"recurringPriceDescription"`

	// Pricing information
	BilledInitialPrice         string          `json:"billedInitialPrice"`
	BilledRecurringPrice       string          `json:"billedRecurringPrice"`
	BilledCurrencyCode         rails.Stringish `json:"billedCurrencyCode"`
	SubscriptionInitialPrice   string          `json:"subscriptionInitialPrice"`
	SubscriptionRecurringPrice string          `json:"subscriptionRecurringPrice"`
	SubscriptionCurrencyCode   rails.Stringish `json:"subscriptionCurrencyCode"`
	AccountingInitialPrice     string          `json:"accountingInitialPrice"`
	AccountingRecurringPrice   string          `json:"accountingRecurringPrice"`
	AccountingCurrencyCode     rails.Stringish `json:"accountingCurrencyCode"`

	// Subscription details
	InitialPeriod      rails.Stringish `json:"initialPeriod"`
	RecurringPeriod    rails.Stringish `json:"recurringPeriod"`
	Rebills            rails.Stringish `json:"rebills"`
	SubscriptionTypeID string          `json:"subscriptionTypeId"`

	// Payment information
	PaymentType    string `json:"paymentType"`
	CardType       string `json:"cardType"`
	PrePaid        string `json:"prePaid"`
	AVSResponse    string `json:"avsResponse"`
	CVV2Response   string `json:"cvv2Response"`
	PaymentAccount string `json:"paymentAccount"`
	ThreeDSecure   string `json:"threeDSecure"`
	CardSubType    string `json:"cardSubType"`

	// Failure information
	FailureReason string `json:"failureReason"`
	FailureCode   string `json:"failureCode"`

	// Additional fields
	ReservationID                  string          `json:"reservationId"`
	DynamicPricingValidationDigest string          `json:"dynamicPricingValidationDigest"`
	AffiliateSystem                string          `json:"affiliateSystem"`
	ReferringURL                   string          `json:"referringUrl"`
	LifeTimeSubscription           rails.Stringish `json:"lifeTimeSubscription"`
	LifeTimePrice                  string          `json:"lifeTimePrice"`
}

// CCBillRefundEvent represents official CCBill Refund webhook v5
type CCBillRefundEvent struct {
	// Core transaction fields
	TransactionID  string `json:"transactionId" validate:"required"`
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Refund information
	Amount       string          `json:"amount"`
	Currency     string          `json:"currency"`
	CurrencyCode rails.Stringish `json:"currencyCode"`
	Reason       string          `json:"reason"`

	// Accounting information
	AccountingAmount       string          `json:"accountingAmount"`
	AccountingCurrency     string          `json:"accountingCurrency"`
	AccountingCurrencyCode rails.Stringish `json:"accountingCurrencyCode"`

	// Payment information
	CardType       string `json:"cardType"`
	PaymentAccount string `json:"paymentAccount"`
	PaymentType    string `json:"paymentType"`
	Last4          string `json:"last4"`
	ExpDate        string `json:"expDate"`
}

// CCBillChargebackEvent represents official CCBill Chargeback webhook v5
type CCBillChargebackEvent struct {
	// Core transaction fields
	TransactionID  string `json:"transactionId" validate:"required"`
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Chargeback information
	Amount       string          `json:"amount"`
	Currency     string          `json:"currency"`
	CurrencyCode rails.Stringish `json:"currencyCode"`
	Reason       string          `json:"reason"`

	// Accounting information
	AccountingAmount       string          `json:"accountingAmount"`
	AccountingCurrency     string          `json:"accountingCurrency"`
	AccountingCurrencyCode rails.Stringish `json:"accountingCurrencyCode"`

	// Payment information
	CardType       string `json:"cardType"`
	PaymentAccount string `json:"paymentAccount"`
	PaymentType    string `json:"paymentType"`
	Bin            string `json:"bin"`
	Last4          string `json:"last4"`
	ExpDate        string `json:"expDate"`
}

// CCBillVoidEvent represents official CCBill Void webhook v5
type CCBillVoidEvent struct {
	// Core transaction fields
	TransactionID  string `json:"transactionId" validate:"required"`
	SubscriptionID string `json:"subscriptionId" validate:"required"`
	ClientAccnum   string `json:"clientAccnum" validate:"required"`
	ClientSubacc   string `json:"clientSubacc" validate:"required"`
	Timestamp      string `json:"timestamp" validate:"required"`

	// Void information
	Amount       string          `json:"amount"`
	Currency     string          `json:"currency"`
	CurrencyCode rails.Stringish `json:"currencyCode"`
	Reason       string          `json:"reason"`

	// Accounting information
	AccountingAmount       string          `json:"accountingAmount"`
	AccountingCurrency     string          `json:"accountingCurrency"`
	AccountingCurrencyCode rails.Stringish `json:"accountingCurrencyCode"`

	// Payment information
	CardType       string `json:"cardType"`
	PaymentAccount string `json:"paymentAccount"`
	PaymentType    string `json:"paymentType"`
	Last4          string `json:"last4"`
	ExpDate        string `json:"expDate"`
}
