package billing

// MessageSettings is a merchant's messages document: which event types send
// the customer a message. An event type it leaves unset keeps its default.
type MessageSettings struct {
	// Events are the settings of each event type, by event type.
	Events map[string]MessageEventSettings `json:"events,omitempty"`
}

// MessageEventSettings are one event type's message settings.
type MessageEventSettings struct {
	// Enabled sends the event type's message; nil keeps its default.
	Enabled *bool `json:"enabled,omitempty"`
}
