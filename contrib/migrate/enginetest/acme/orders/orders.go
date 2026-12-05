// Package orders is the acme example's module that switches from numbered
// migrations: its first two releases created the orders table with
// Ledger.Apply, and from the release that switches on it declares the table
// once, like every other module. The application names its old ledger rows
// in Config.Legacy, so Auto adopts them as history and only applies what the
// declaration adds: a status with the check that limits it, and a backfill of
// the status for the orders paid before it existed.
package orders

import (
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/sqlite"
)

// Owner is the name the ledger records this module's rows under. It is the
// owner its numbered migrations were recorded under too, which is what lets
// the application adopt them in place.
const Owner = "acme/orders"

// T is the orders table.
var T = sqlb.Table{Name: "orders"}

// The columns, typed.
var (
	// ID is the key.
	ID = sqlb.Col[int64](T, "id")
	// State is where the order stands, one of the Status values.
	State = sqlb.Col[string](T, "status")
	// Amount is what the order costs, in cents, always above zero.
	Amount = sqlb.Col[int64](T, "amount_cents")
	// PaidAt is when the order was paid, NULL while it is not.
	PaidAt = sqlb.Col[*time.Time](T, "paid_at")
)

// The values State takes. A check on the table refuses any other.
const (
	// Pending is an order not paid yet, every new order's status.
	Pending = "pending"
	// Paid is an order paid.
	Paid = "paid"
	// Void is an order cancelled.
	Void = "void"
)

// The table's named constraints, each declared once so the declaration and a
// rename or retirement hint name the same value.
var (
	// AmountPositive is the check the first numbered migration created.
	AmountPositive = ddl.TableConstraint{Table: T, Name: "orders_amount_positive"}
	// StatusValues limits State to Pending, Paid and Void.
	StatusValues = ddl.TableConstraint{Table: T, Name: "orders_status_values"}
)

// Contribution is the module as the release that switches declares it. The
// table is what the numbered migrations made, orders_paid_at index included,
// plus State and the check on it; on a database those migrations made, Auto
// adds the column and the check, then runs the backfill.
func Contribution(d render.Dialect) migrate.Contribution {
	cols := []ddl.ColumnSpec{
		ddl.Column(ID), ddl.Column(State).Default(Pending), ddl.Column(Amount), ddl.Column(PaidAt),
	}
	checks := []ddl.Constraint{
		ddl.Check(AmountPositive, sqlb.Greater(Amount, 0)),
		ddl.OneOf(StatusValues, State, Pending, Paid, Void),
	}
	var table migrate.Table
	if render.DialectName(d) == render.DialectSQLite {
		table = sqlite.CreateTable(T).Columns(cols).Constraint(checks...).
			Clause(sqlite.PrimaryKey(ID)).
			Index(sqlite.CreateIndex(sqlite.Index{Name: "orders_paid_at"}, T).OnColumns(PaidAt))
	} else {
		table = pg.CreateTable(T).Columns(cols).Constraint(checks...).
			Clause(pg.PrimaryKey(ID), pg.ColumnComment(Amount, "what the order costs, in cents")).
			Index(pg.CreateIndex(pg.Index{Name: "orders_paid_at"}, T).OnColumns(PaidAt))
	}
	return migrate.Contribution{
		Owner:      Owner,
		Generation: 1,
		Engines:    []migrate.Engine{migrate.EnginePostgres, migrate.EngineSQLite},
		Tables:     []migrate.Table{table},
		Statements: []migrate.Statement{
			// Orders paid before the status column existed carry a paid_at
			// and the default status. On a fresh database the table is
			// empty and the UPDATE changes no row; either way it runs once.
			migrate.Once("backfill_paid_status", migrate.Write(
				sqlb.NewUpdate(d).Table(T).Set(sqlb.Set(State, Paid)).Where(sqlb.IsNotNull(PaidAt)),
			)),
		},
	}
}
