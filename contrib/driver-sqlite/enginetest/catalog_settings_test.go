package enginetest

import (
	"context"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/schema"
)

// TestCatalog_SQLiteReadsSettings declares everything a CREATE TABLE and a
// CREATE INDEX can say that schema's types have no field for, and reads it back
// from the text sqlite_master keeps, by name and value; what states SQLite's
// own default, ON CONFLICT ABORT or NOT DEFERRABLE, states nothing.
func TestCatalog_SQLiteReadsSettings(t *testing.T) {
	db := catalogDB(t,
		`CREATE TABLE users (id INTEGER PRIMARY KEY ON CONFLICT FAIL AUTOINCREMENT, [code] TEXT NOT NULL ON CONFLICT IGNORE CONSTRAINT code_once UNIQUE ON CONFLICT REPLACE,
			boss INTEGER REFERENCES users (id) DEFERRABLE INITIALLY DEFERRED, nick TEXT NOT NULL ON CONFLICT ABORT,
			CONSTRAINT users_boss FOREIGN KEY (boss) REFERENCES users (id) NOT DEFERRABLE INITIALLY IMMEDIATE,
			CONSTRAINT users_nick UNIQUE (nick) ON CONFLICT ABORT) STRICT`,
		`CREATE TABLE pairs (a TEXT, b TEXT, PRIMARY KEY (a DESC, b) ON CONFLICT REPLACE) WITHOUT ROWID`,
		`CREATE UNIQUE INDEX pairs_low ON pairs (lower(a) COLLATE nocase DESC, b) WHERE b <> 'x, y'`,
		`CREATE INDEX pairs_plain ON pairs (b DESC) WHERE b > ''`)
	snap, err := catalog.Read(context.Background(), db, sqlite.Dialect{}, []string{"users", "pairs"})
	if err != nil {
		t.Fatal(err)
	}
	pk, col, ix, con := schema.SettingOfPrimaryKey, schema.SettingOfColumn, schema.SettingOfIndex, schema.SettingOfConstraint
	for table, want := range map[string][]schema.Setting{
		"users": {
			{Name: schema.SettingStrict, Value: "true"},
			{Of: pk, Name: schema.SettingConflict, Value: "FAIL"},
			{Of: pk, Name: schema.SettingAutoincrement, Value: "true"},
			{Of: ix, Object: "code_once", Name: schema.SettingConflict, Value: "REPLACE"},
			{Of: col, Object: "code", Name: schema.SettingNotNullConflict, Value: "IGNORE"},
			{Of: con, Name: schema.SettingDeferrable, Value: "INITIALLY DEFERRED"},
		},
		"pairs": {
			{Name: schema.SettingWithoutRowID, Value: "true"},
			{Of: pk, Name: schema.SettingKeyOrder + " 1", Value: "DESC"},
			{Of: pk, Name: schema.SettingConflict, Value: "REPLACE"},
			{Of: ix, Object: "pairs_low", Name: schema.SettingUnique, Value: "true"},
			{Of: ix, Object: "pairs_low", Name: schema.SettingKey + " 1", Value: "lower(a)"},
			{Of: ix, Object: "pairs_low", Name: schema.SettingKeyCollation + " 1", Value: "nocase"},
			{Of: ix, Object: "pairs_low", Name: schema.SettingKeyOrder + " 1", Value: "DESC"},
			{Of: ix, Object: "pairs_low", Name: schema.SettingKey + " 2", Value: "b"},
			{Of: ix, Object: "pairs_low", Name: schema.SettingPredicate, Value: "b <> 'x, y'"},
		},
	} {
		if got := snap.Tables[table].Settings; !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", table, got, want)
		}
	}
}
