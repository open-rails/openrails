package messages

import "github.com/open-rails/helpers/message"

// content is a published notice's data: its message without the recipient,
// whom the publication names, and the brand its sender renders it in. The
// destination delivers it as it decides: an inbox entry, an email or an SMS.
// It holds no secret: a notice is stored and shown.
type content struct {
	Title  string         `json:"title"`
	Body   string         `json:"body"`
	Fields []contentField `json:"fields"`
	Link   *contentLink   `json:"link,omitempty"`
	Locale string         `json:"locale"`
	// Brand is the merchant's slug: its key among the receiving host's
	// email brands.
	Brand string `json:"brand"`
	// Livemode is false for a fact on a PSP that moves no real money, as
	// Stripe marks a test event: the receiver decides whether to tell it.
	Livemode bool `json:"livemode"`
	// EmailEligible is the producer's email policy for the fact.
	EmailEligible bool `json:"email_eligible"`
}

// contentField is message.Field: type "data" is a fact a sender does not
// show, for a host that renders the notice itself.
type contentField struct {
	Key   string            `json:"key"`
	Label string            `json:"label,omitempty"`
	Value string            `json:"value"`
	Type  message.FieldType `json:"type,omitempty"`
}

type contentLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

func contentOf(m message.Message, brand string, livemode, emailEligible bool) content {
	c := content{Title: m.Title, Body: m.Body, Fields: make([]contentField, len(m.Fields)), Locale: m.Locale, Brand: brand,
		Livemode: livemode, EmailEligible: emailEligible}
	if m.Link != nil {
		c.Link = &contentLink{Label: m.Link.Label, URL: m.Link.URL}
	}
	for i, f := range m.Fields {
		c.Fields[i] = contentField{Key: f.Key, Label: f.Label, Value: f.Value, Type: f.Type}
	}
	return c
}
