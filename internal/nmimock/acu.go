package nmimock

import "encoding/json"

// ACUResult is an Automatic Card Updater outcome: the event NMI posts.
type ACUResult string

const (
	ACUUpdated         ACUResult = "acu.summary.automaticallyupdated"
	ACUClosedAccount   ACUResult = "acu.summary.closedaccount"
	ACUContactCustomer ACUResult = "acu.summary.contactcustomer"
)

// ACUCard is one card an updater run reports: a vault's billing entry (Vault,
// BillingID empty for its primary card) or a schedule's (Schedule alone). An
// update gives the card Brand, Last4 and Exp (MMYY); empty keeps any of them.
type ACUCard struct {
	Vault, BillingID, Schedule string
	Brand, Last4, Exp          string
}

// RunAccountUpdater is one run of NMI's Automatic Card Updater over cards:
// an update replaces a card's number or expiry; a closed account or contact
// customer pauses the live schedules charging it. It returns the run's
// summary as NMI posts it, merchant naming the gateway account.
func (m *Mock) RunAccountUpdater(merchant, eventID string, result ACUResult, cards ...ACUCard) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	var vaultCards, vaultExpiries, scheduleCards, scheduleExpiries []obj
	for _, c := range cards {
		vault, schedule := c.Vault, ""
		if vault == "" {
			s := m.mustSchedule(c.Schedule)
			vault, schedule = s.Vault, s.ID
		}
		v := m.mustVault(vault)
		card, ok := v.cardFor(c.BillingID)
		if !ok {
			panic("nmimock: vault " + vault + " has no billing " + c.BillingID)
		}
		number := result == ACUUpdated && (c.Last4 != "" && c.Last4 != card.Last4 || c.Brand != "" && c.Brand != card.Brand)
		if result == ACUUpdated {
			if c.Brand != "" {
				card.Brand = c.Brand
			}
			if c.Last4 != "" {
				card.Last4 = c.Last4
			}
			if c.Exp != "" {
				card.Exp = c.Exp
			}
		} else {
			for _, s := range m.schedules {
				if !s.Deleted && (s.ID == schedule || schedule == "" && s.Vault == vault) {
					s.Paused = true
				}
			}
		}
		entry := obj{"cc_number": maskedACUNumber(*card), "cc_exp": acuExp(card.Exp), "first_name": v.FirstName, "last_name": v.LastName, "email": v.Email, "phone": ""}
		switch {
		case schedule != "":
			entry["subscription_id"] = schedule
		default:
			entry["customer_vault_id"], entry["billing_id"] = v.ID, v.BillingID
			if c.BillingID != "" {
				entry["billing_id"] = c.BillingID
			}
		}
		switch {
		case schedule != "" && (number || result != ACUUpdated):
			scheduleCards = append(scheduleCards, entry)
		case schedule != "":
			scheduleExpiries = append(scheduleExpiries, entry)
		case number || result != ACUUpdated:
			vaultCards = append(vaultCards, entry)
		default:
			vaultExpiries = append(vaultExpiries, entry)
		}
	}
	body := obj{
		"updated_date": m.now().UTC().Format("2006-01-02"),
		"merchant":     obj{"id": merchant, "name": "Test Account"},
		"cards_checked": obj{
			"customer_vault": obj{"checked": len(m.vaults), "updated": len(vaultCards) + len(vaultExpiries)},
			"subscriptions":  obj{"checked": len(m.schedules), "updated": len(scheduleCards) + len(scheduleExpiries)},
		},
	}
	if result == ACUUpdated {
		body["vault_count_updated_cards"], body["vault_updated_cards"] = len(vaultCards), list(vaultCards)
		body["vault_count_updated_expiration_dates"], body["vault_updated_expiration_dates"] = len(vaultExpiries), list(vaultExpiries)
		body["recurring_count_updated_cards"], body["recurring_updated_cards"] = len(scheduleCards), list(scheduleCards)
		body["recurring_count_updated_expiration_dates"], body["recurring_updated_expiration_dates"] = len(scheduleExpiries), list(scheduleExpiries)
	} else {
		suffix := "closed_account"
		if result == ACUContactCustomer {
			suffix = "contact_customer"
		}
		body["vault_count_updated_"+suffix], body["vault_updates"] = len(vaultCards), list(vaultCards)
		body["recurring_count_updated_"+suffix], body["recurring_updates"] = len(scheduleCards), list(scheduleCards)
	}
	raw, err := json.Marshal(obj{"event_id": eventID, "event_type": string(result), "event_body": body})
	if err != nil {
		panic(err)
	}
	return raw
}

func list(entries []obj) []obj {
	if entries == nil {
		return []obj{}
	}
	return entries
}

// maskedACUNumber is a summary's card number: its BIN, six stars, last four.
func maskedACUNumber(c Card) string { return binFor(c) + "******" + c.Last4 }

// acuExp is a summary's expiry, MM/YY, from a card's MMYY.
func acuExp(exp string) string {
	if exp == "" {
		exp = "1235"
	}
	return exp[:2] + "/" + exp[2:]
}
