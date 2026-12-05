package packages_test

import (
	"fmt"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/schema"
)

// Example_catalogCompareDefault compares declared defaults with what each
// engine's catalogue printed for them, measured on Postgres, MySQL and SQLite:
// a reprinted literal is the same default, a changed one is not, and two
// expressions that differ in spelling are only maybe different.
func Example_catalogCompareDefault() {
	status := schema.Column{Name: "status", Type: schema.TypeText, Default: "'new'"}
	pgPrinted := "'new'::text"
	changed := "'old'::text"
	fmt.Println(catalog.CompareDefault(status, &pgPrinted) == catalog.DefaultsEqual)
	fmt.Println(catalog.CompareDefault(status, &changed) == catalog.DefaultsDiffer)
	fmt.Println(catalog.CompareDefault(status, nil) == catalog.DefaultsDiffer)

	made := schema.Column{Name: "made", Type: schema.TypeTimestamp, Default: "(now())"}
	other := "clock_timestamp()"
	fmt.Println(catalog.CompareDefault(made, &other) == catalog.DefaultsMayDiffer)
	fmt.Println(catalog.HasDefault("NULL::text"), catalog.HasDefault("'new'"))
	// Output:
	// true
	// true
	// true
	// true
	// false true
}

// Example_catalogPredicatesByText compares two partial-index predicates with
// no database: a respelling the engines ignore is the same, and anything else
// is not compared, never the same.
func Example_catalogPredicatesByText() {
	widgets := schema.Table{Name: "widgets"}
	m, _ := catalog.PredicatesByText(widgets, `"status" = 'new'`, "(status = 'new')")
	fmt.Println(m == catalog.PredicateSame)
	m, why := catalog.PredicatesByText(widgets, "status = 'new'", "(status = 'new'::text)")
	fmt.Println(m == catalog.PredicateNotCompared, why)
	// Output:
	// true
	// true the texts differ and no database was asked
}
