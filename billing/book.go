package billing

// BookStatus is the billing book in this database. A copy of the database
// (a restore, a clone) is a separate book that writes nothing to providers,
// whatever its merchants' controls say, until it is armed.
type BookStatus struct {
	// Armed: this database is the book's live copy.
	Armed bool `json:"armed"`
}

// ArmBookParams arm this database's billing book.
type ArmBookParams struct {
	// By is who attests that every other copy using the same PSP accounts is
	// stopped for good; required. Two armed copies collect the same renewal
	// twice.
	By string `json:"by"`
}
