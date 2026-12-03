package reconcile

type Engine struct{}

func NewEngine() *Engine { return &Engine{} }

func defaults() *Engine { return NewEngine() }
