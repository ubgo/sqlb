package pg

import (
	"fmt"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
)

// Serial is the Postgres type serial, for an integer key numbered by a
// sequence, as tables made before identity columns existed have them:
// ddl.Column(id).As(pg.Serial[int32]()). BigSerial is the bigint form.
//
// The one word makes an integer column, NOT NULL, a sequence
// <table>_<column>_seq the column owns, and a default drawn from it. A new
// table should prefer Identity, the standard form; Serial and BigSerial exist
// so a table an older release made with them can be declared as it is, and
// adopted with no change. They describe the column as Postgres makes it, its
// integer type, NOT NULL and schema.IdentitySerial with no default, which is
// how catalog.Read reports a column whose default draws from a sequence it
// owns, by ownership and not by the sequence's name: the name follows the
// table's name when the column was made, cut to fit 63 bytes, and stays when
// the table is renamed (measured on Postgres 17 and 18). A default beside it
// is refused at Build, since the type is the default.
func Serial[T ~int32]() ddl.SQLType[T] { return serialType[T]{spelling: kwSerial, typ: schema.TypeInt} }

// BigSerial is the Postgres type bigserial, Serial's bigint form:
// ddl.Column(id).As(pg.BigSerial[int64]()).
func BigSerial[T ~int64]() ddl.SQLType[T] {
	return serialType[T]{spelling: kwBigSerial, typ: schema.TypeBigInt}
}

// The serial types' spellings.
const (
	kwSerial    = "serial"
	kwBigSerial = "bigserial"
)

// serialType is a serial type: its spelling and the portable integer type it
// makes. It is made only by Serial and BigSerial.
type serialType[T any] struct {
	spelling string
	typ      schema.Type
}

// TypeOf types the serial type to T for ddl.SQLType.
func (serialType[T]) TypeOf(T) {}

// Spelling is the type's word, on Postgres only: no other engine has it.
func (s serialType[T]) Spelling(d sqlb.Dialect) (string, error) {
	if sqlb.DialectName(d) != sqlb.DialectPostgres {
		return "", fmt.Errorf("%w: %s under %q", sqlb.ErrUnsupportedDialect, s.spelling, sqlb.DialectName(d))
	}
	return s.spelling, nil
}

// DescribeValueSource describes the column as Postgres makes it: its integer
// type, NOT NULL, and an identity of kind schema.IdentitySerial.
func (s serialType[T]) DescribeValueSource(c *schema.Column) {
	c.Type, c.Identity, c.Nullable = s.typ, schema.IdentitySerial, false
}
