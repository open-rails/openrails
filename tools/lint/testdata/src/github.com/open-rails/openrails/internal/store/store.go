package store

import (
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/open-rails/helpers/vault" // want `imports github.com/open-rails/helpers/vault: the library opens no connection`
)

func open() (*pgxpool.Pool, error) {
	return pgxpool.New("postgres://") // want `pgxpool.New: the library opens no connection`
}

func session() (*pgxpool.Pool, error) {
	return pgxpool.New("postgres://") //openrails:connection a dialed session of its own
}
