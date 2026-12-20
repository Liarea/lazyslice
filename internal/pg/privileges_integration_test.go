// SPDX-License-Identifier: Apache-2.0

//go:build integration

package pg

import (
	"context"
	"slices"
	"testing"

	"github.com/Liarea/lazyslice/internal/dsn"
)

// Privileges names every schema that holds a table, once each and in order,
// so the read-only role the header recommends can read a table outside
// public; a schema with no table in it is left out.
func TestPrivilegesListsEverySchemaHoldingATable(t *testing.T) {
	ctx := context.Background()
	f := newGateFixture(ctx, t)

	url := f.database(ctx, t, "privileges_schemas",
		`CREATE SCHEMA app`,
		`CREATE SCHEMA "Billing"`,
		`CREATE SCHEMA empty_one`,
		`CREATE TABLE app.accounts (id bigint PRIMARY KEY)`,
		`CREATE TABLE app.orders (id bigint PRIMARY KEY)`,
		`CREATE TABLE "Billing".invoices (id bigint PRIMARY KEY)`,
		`CREATE TABLE public.notes (id bigint PRIMARY KEY)`,
	)
	src, err := OpenSource(ctx, dsn.DSN(url))
	if err != nil {
		t.Fatalf("opening the source: %v", err)
	}
	defer src.Close()

	priv, err := src.Privileges(ctx)
	if err != nil {
		t.Fatalf("Privileges: %v", err)
	}
	want := []string{"Billing", "app", "public"}
	if !slices.Equal(priv.Schemas, want) {
		t.Errorf("Privileges().Schemas = %q, want %q", priv.Schemas, want)
	}
}
