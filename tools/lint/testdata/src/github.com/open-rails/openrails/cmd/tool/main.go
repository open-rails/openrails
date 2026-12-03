package main

import (
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if _, err := pgxpool.New("postgres://"); err != nil {
		log.Fatal(err)
	}
}
