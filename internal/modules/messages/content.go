package messages

import "github.com/open-rails/helpers/message"

// content is a published notice's data: its message without the recipient,
// whom the publication names. The destination delivers it as it decides: an
// inbox entry, an email or an SMS.
type content struct {
	Title  string         `json:"title"`
	Body   string         `json:"body"`
	Fields []contentField `json:"fields"`
	Link   *contentLink   `json:"link,omitempty"`
	Locale string         `json:"locale"`
	From   *contentFrom   `json:"from,omitempty"`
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

type contentFrom struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

func contentOf(m message.Message) content {
	c := content{Title: m.Title, Body: m.Body, Fields: make([]contentField, len(m.Fields)), Locale: m.Locale}
	if m.Link != nil {
		c.Link = &contentLink{Label: m.Link.Label, URL: m.Link.URL}
	}
	for i, f := range m.Fields {
		c.Fields[i] = contentField{Key: f.Key, Label: f.Label, Value: f.Value, Type: f.Type}
	}
	if m.From != nil {
		c.From = &contentFrom{Name: m.From.Name, Email: m.From.Email}
	}
	return c
}
