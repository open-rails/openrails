package db_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/internal/db"
)

func TestDBReadPoolAccessorsAndNilSafety(t *testing.T) {
	var nilDB *db.DB
	if nilDB.HasReadPool() {
		t.Fatal("nil DB must not report a read pool")
	}
	if nilDB.ReadPool() != nil {
		t.Fatal("nil DB ReadPool must be nil")
	}
	if nilDB.ReadDataPool() != nil {
		t.Fatal("nil DB ReadDataPool must be nil")
	}
	nilDB.SetReadPool(&pgxpool.Pool{})

	primary := &pgxpool.Pool{}
	replica := &pgxpool.Pool{}
	d, err := db.NewWithPGXPool(nil, primary, "billing")
	if err != nil {
		t.Fatalf("NewWithPGXPool: %v", err)
	}
	if d.HasReadPool() {
		t.Fatal("fresh DB must not report a read pool")
	}
	if d.ReadPool() != primary {
		t.Fatal("ReadPool must fall back to primary when unset")
	}
	if d.ReadDataPool().Raw() != primary {
		t.Fatal("ReadDataPool must fall back to primary when unset")
	}

	d.SetReadPool(primary)
	if d.HasReadPool() {
		t.Fatal("setting primary pool as read pool must not report a distinct read pool")
	}
	if d.ReadPool() != primary {
		t.Fatal("ReadPool must still return primary")
	}

	d.SetReadPool(replica)
	if !d.HasReadPool() {
		t.Fatal("distinct read pool must report HasReadPool() == true")
	}
	if d.ReadPool() != replica {
		t.Fatal("ReadPool must return configured read pool")
	}
	if d.ReadDataPool().Raw() != replica {
		t.Fatal("ReadDataPool must wrap configured read pool")
	}
	if d.Pool() != primary {
		t.Fatal("Pool must still return primary")
	}
	if d.DataPool().Raw() != primary {
		t.Fatal("DataPool must still wrap primary")
	}

	d.SetReadPool(nil)
	if d.HasReadPool() {
		t.Fatal("clearing read pool must report HasReadPool() == false")
	}
	if d.ReadPool() != primary {
		t.Fatal("ReadPool must fall back to primary after clear")
	}
}
