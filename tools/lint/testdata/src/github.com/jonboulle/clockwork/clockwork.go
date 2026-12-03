package clockwork

type Clock interface{}

func NewRealClock() Clock { return nil }
