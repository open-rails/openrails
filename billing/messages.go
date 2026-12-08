package billing

// MessageSettings is a merchant's messages document: which event types send
// the customer a message. An event type it leaves unset keeps its default.
type MessageSettings struct {
	// DefaultLocale is the merchant's default BCP-47 language tag (for example
	// "en", "es", "ja", or "pt-BR") carried on customer notices when no
	// customer locale is known. Empty defaults to "en".
	DefaultLocale string `json:"default_locale,omitempty" yaml:"default_locale,omitempty"`
	// Events are the settings of each event type, by event type.
	Events map[string]MessageEventSettings `json:"events,omitempty"`
}

// MessageEventSettings are one event type's message settings.
type MessageEventSettings struct {
	// Enabled sends the event type's message; nil keeps its default.
	Enabled *bool `json:"enabled,omitempty"`
	// LeadDays is how many days before the scheduled event a reminder is sent
	// (valid for subscription_renewal_upcoming, between 1 and 60; nil keeps
	// the default lead time).
	LeadDays *int `json:"lead_days,omitempty" yaml:"lead_days,omitempty"`
}
