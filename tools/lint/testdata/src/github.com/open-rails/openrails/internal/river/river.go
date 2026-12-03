package river

import "github.com/open-rails/openrails/internal/reconcile"

func refresh() {
	reconcile.NewEngine() //openrails:pull the provider refresh job, until imports replace it
}

func other() {
	reconcile.NewEngine() // want `reconcile.NewEngine: only the provider refresh job builds the reconcile engine`
}
