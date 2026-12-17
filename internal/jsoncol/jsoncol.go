// Package jsoncol reads what a driver hands back for a JSON column.
//
// It is shared by the two result strategies, bind and scan, which are peers
// and may not import each other. The value a driver returns for a JSON column
// differs by engine and driver: Postgres through pgx returns []byte for json
// and jsonb, SQLite returns a string because JSON is stored as TEXT, MySQL
// returns []byte. Both strategies must accept exactly the same set, so the
// rule lives once, here, and imports only the standard library.
package jsoncol

import (
	"encoding/json"
	"fmt"
)

// Raw returns the JSON text src holds, or nil for SQL NULL.
//
// A []byte is copied, because a driver may reuse its buffer for the next row
// and a reader that kept it would see earlier rows rewritten. Any other type is
// an error naming it rather than a guess: no driver this module supports
// returns one, and the day one does it should say so.
func Raw(src any) ([]byte, error) {
	switch v := src.(type) {
	case nil:
		return nil, nil
	case []byte:
		return append([]byte(nil), v...), nil
	case string:
		return []byte(v), nil
	default:
		return nil, fmt.Errorf("cannot read %T as a JSON column", src)
	}
}

// Decode sets *dst from src: the zero value for SQL NULL, otherwise the JSON
// text unmarshalled into a zeroed *dst.
//
// *dst is zeroed first so a row never inherits fields from the previous row
// scanned through the same pointer: json.Unmarshal into a struct leaves a field
// the text does not mention untouched, and into a map it adds keys.
func Decode[T any](src any, dst *T) error {
	raw, err := Raw(src)
	if err != nil {
		return err
	}
	var zero T
	*dst = zero
	if raw == nil {
		return nil
	}
	return json.Unmarshal(raw, dst)
}
