package db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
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

func TestAssertMerchantScopeInProcess(t *testing.T) {
	primary := &pgxpool.Pool{}
	d, err := db.NewWithPGXPool(nil, primary, "billing")
	if err != nil {
		t.Fatalf("NewWithPGXPool: %v", err)
	}
	mid1 := billing.MerchantID(uuid.New())
	mid2 := billing.MerchantID(uuid.New())

	var unscoped *db.ErrUnscopedMerchantWork
	if err := d.AssertMerchantScope(context.Background(), "op"); !errors.As(err, &unscoped) {
		t.Fatalf("expected ErrUnscopedMerchantWork without merchant, got %v", err)
	}
	if err := d.AssertMerchantScope(merchant.WithID(context.Background(), mid1), "op"); !errors.As(err, &unscoped) {
		t.Fatalf("expected ErrUnscopedMerchantWork without scope, got %v", err)
	}

	scopedCtx, release, err := d.WithMerchantConn(merchant.WithID(context.Background(), mid1))
	if err != nil {
		t.Fatalf("WithMerchantConn: %v", err)
	}
	defer release()

	if err := d.AssertMerchantScope(scopedCtx, "op"); err != nil {
		t.Fatalf("expected matching scope to pass, got %v", err)
	}
	if err := d.AssertMerchantScope(merchant.WithID(scopedCtx, mid2), "op"); !errors.As(err, &unscoped) {
		t.Fatalf("expected ErrUnscopedMerchantWork on mismatched merchant, got %v", err)
	} else if unscoped.Got != mid1.String() {
		t.Fatalf("expected Got=%s, got %q", mid1, unscoped.Got)
	}
}
