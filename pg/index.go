package pg

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
)

const (
	kwCreateIndex  = "CREATE INDEX"
	kwCreateUnique = "CREATE UNIQUE INDEX"
	kwConcurrently = "CONCURRENTLY"
	kwInclude      = "INCLUDE"
	kwWith         = "WITH"
	kwAlterIndex   = "ALTER INDEX"
	kwDropIndex    = "DROP INDEX"
	kwDesc         = "DESC"
	kwAsc          = "ASC"
	kwComment      = "COMMENT ON"
	kwIs           = "IS"
	kwNull         = "NULL"
)

// Index is a Postgres index, declared once as a value and named by every
// statement that creates, renames, drops or comments on it.
type Index struct{ Schema, Name string }

// IndexMethod is an index access method. It is an open set on purpose: an
// extension adds one, vector.HNSW, without editing this package.
type IndexMethod string

// The access methods Postgres ships.
const (
	BTree  IndexMethod = "btree"
	Hash   IndexMethod = "hash"
	GiST   IndexMethod = "gist"
	SPGiST IndexMethod = "spgist"
	GIN    IndexMethod = "gin"
	BRIN   IndexMethod = "brin"
)

// OpClass is an operator class, typed to the Go type of the column it indexes,
// so jsonb_path_ops on a text column does not compile. An extension makes its
// own with NewOpClass.
type OpClass[T any] struct{ name string }

// NewOpClass makes an operator class for columns of Go type T.
func NewOpClass[T any](name string) OpClass[T] { return OpClass[T]{name: name} }

// NullableOps is the same operator class for a nullable column of the same
// type, a *string where the class was made for string. It is a function rather
// than a method because a method on OpClass[T] returning OpClass[*T] is an
// instantiation cycle Go refuses.
func NullableOps[T any](o OpClass[T]) OpClass[*T] { return OpClass[*T](o) }

// The jsonb operator classes. JSONBPathOps is smaller and faster and serves
// only @>; JSONBOps, the default, also serves the key-existence operators.
var (
	JSONBPathOps = NewOpClass[json.RawMessage]("jsonb_path_ops")
	JSONBOps     = NewOpClass[json.RawMessage]("jsonb_ops")
)

// IndexParam is one storage parameter in WITH (...), an extension's tuning
// knob such as HNSW's m.
type IndexParam struct {
	name  string
	value int64
}

// NewIndexParam makes a storage parameter with an integer value, which is what
// every index parameter a library tunes takes.
func NewIndexParam(name string, value int64) IndexParam { return IndexParam{name: name, value: value} }

// IndexElement is one key of an index: a column or an expression, with its
// sort order and operator class. IndexKey and IndexExpr make them.
type IndexElement interface {
	WriteIndexElement(b *strings.Builder, a *sqlb.Args)
	// IndexColumns is the table's columns the element names, which the
	// statement checks belong to the indexed table.
	IndexColumns() []ddl.ColumnRef
}

// IndexKeyElem is a column or expression key.
type IndexKeyElem[T any] struct {
	e       sqlb.Expr[T]
	isExpr  bool
	opclass string
	// opclassSet is true once Opclass was called, so an OpClass[T]{} with no
	// name is refused rather than read as "no operator class".
	opclassSet bool
	// opclassParams are the operator class's own parameters, which an
	// extension's index method takes and nothing else can pass.
	opclassParams []StorageParameter
	dir           string
	nulls         string
	// collation is the collation the key compares under, the zero value
	// for its column's.
	collation Collation
}

// IndexKey indexes a column.
func IndexKey[T any](col sqlb.Expr[T]) IndexKeyElem[T] { return IndexKeyElem[T]{e: col} }

// IndexExpr indexes an expression, lower(email) say; a query uses the index
// only when it filters on the same expression.
func IndexExpr[T any](e sqlb.Expr[T]) IndexKeyElem[T] { return IndexKeyElem[T]{e: e, isExpr: true} }

// Desc sorts the key descending.
func (k IndexKeyElem[T]) Desc() IndexKeyElem[T] { k.dir = kwDesc; return k }

// Asc sorts the key ascending, the default, written out.
func (k IndexKeyElem[T]) Asc() IndexKeyElem[T] { k.dir = kwAsc; return k }

// NullsFirst sorts NULLs first.
func (k IndexKeyElem[T]) NullsFirst() IndexKeyElem[T] { k.nulls = kwNullsFirst; return k }

// NullsLast sorts NULLs last.
func (k IndexKeyElem[T]) NullsLast() IndexKeyElem[T] { k.nulls = kwNullsLast; return k }

// Collate makes the key compare under a collation of its own rather than
// its column's: a unique index that ignores case on a column that does not,
// or a "C" index for byte-order prefix searches on a column with a
// linguistic collation. A query uses the index only when it compares under
// the same collation (pg.Collate). The name is written as one identifier, as
// ColumnCollate writes it, which Postgres finds through the search path;
// Collation names one in a schema. Describe reports it in Collations.
// Postgres keeps a key's own collation when its column's changes later, so
// such a key keeps the uniqueness it enforces (measured on 17 and 18). A key
// of a type that takes no collation is refused by the server.
func (k IndexKeyElem[T]) Collate(collation string) IndexKeyElem[T] {
	k.collation = Collation{Name: collation}
	return k
}

// Collation is Collate with a collation qualified by its schema, as
// ColumnCollation is to ColumnCollate; Describe reports it as schema.name.
// A Collation with a schema and no name fails Build with ErrEmptyName.
func (k IndexKeyElem[T]) Collation(c Collation) IndexKeyElem[T] { k.collation = c; return k }

// Opclass gives the key an operator class for its Go type.
func (k IndexKeyElem[T]) Opclass(o OpClass[T]) IndexKeyElem[T] {
	k.opclass, k.opclassSet = o.name, true
	return k
}

// WriteIndexElement renders the key, its columns bare.
func (k IndexKeyElem[T]) WriteIndexElement(b *strings.Builder, a *sqlb.Args) {
	sql := a.Bare(func() string { return k.e.SQL(a) })
	if k.isExpr {
		sql = "(" + sql + ")"
	} else if k.e.Name() == "" {
		a.Fail(ddl.ErrNotAColumn)
		return
	}
	b.WriteString(sql)
	switch c := k.collation; {
	case c.Name == "" && c.Schema != "":
		a.Fail(ErrEmptyName)
		return
	case c.Name != "":
		b.WriteString(" " + kwCollate + " " + qualified(a.Dialect(), c.Schema, c.Name))
	}
	if k.opclassSet && k.opclass == "" {
		a.Fail(ddl.ErrZeroValue)
		return
	}
	opclass := quoteOpt(a, k.opclass)
	if opclass != "" && len(k.opclassParams) > 0 {
		opclass += " (" + strings.Join(parameterList(a, k.opclassParams), ", ") + ")"
	}
	for _, s := range []string{opclass, k.dir, k.nulls} {
		if s != "" {
			b.WriteString(" " + s)
		}
	}
}

func quoteOpt(a *sqlb.Args, name string) string {
	if name == "" {
		return ""
	}
	return a.Dialect().QuoteIdent(name)
}

// IndexColumns is the column a column key names; an expression key names
// none that can be checked.
func (k IndexKeyElem[T]) IndexColumns() []ddl.ColumnRef {
	if k.isExpr {
		return nil
	}
	return []ddl.ColumnRef{k.e}
}

// indexCore is what CREATE INDEX and its complete form share.
type indexCore struct {
	ix                    Index
	t                     sqlb.Table
	unique, ifNotExists   bool
	concurrently, nullsND bool
	// onlyTable writes ON ONLY, which creates a partitioned table's index
	// without building it on the partitions.
	onlyTable bool
	method    IndexMethod
	keys      []IndexElement
	include   []ddl.ColumnRef
	params    []IndexParam
	where     sqlb.Predicate
	hasWhere  bool
}

func (c indexCore) derive() indexCore {
	c.keys = slices.Clone(c.keys)
	c.include = slices.Clone(c.include)
	c.params = slices.Clone(c.params)
	return c
}

// CreateIndexQuery is a CREATE INDEX with no key yet, which has no Build.
type CreateIndexQuery struct{ core indexCore }

// CreateIndexReady is a CREATE INDEX with at least one key.
type CreateIndexReady struct{ core indexCore }

// CreateIndex starts an index ix on table t.
func CreateIndex(ix Index, t sqlb.Table) *CreateIndexQuery {
	return &CreateIndexQuery{core: indexCore{ix: ix, t: t}}
}

// Unique makes the index refuse duplicate keys.
func (x *CreateIndexQuery) Unique() *CreateIndexQuery {
	c := x.core.derive()
	c.unique = true
	return &CreateIndexQuery{core: c}
}

// IfNotExists makes creating an existing index a no-op.
func (x *CreateIndexQuery) IfNotExists() *CreateIndexQuery {
	c := x.core.derive()
	c.ifNotExists = true
	return &CreateIndexQuery{core: c}
}

// Concurrently builds without blocking writes; see CreateIndexReady.Concurrently.
func (x *CreateIndexQuery) Concurrently() *CreateIndexQuery {
	c := x.core.derive()
	c.concurrently = true
	return &CreateIndexQuery{core: c}
}

// Using picks the access method; btree when not given.
func (x *CreateIndexQuery) Using(m IndexMethod) *CreateIndexQuery {
	c := x.core.derive()
	c.method = m
	return &CreateIndexQuery{core: c}
}

// On gives the keys, at least one, and so completes the statement.
func (x *CreateIndexQuery) On(first IndexElement, more ...IndexElement) *CreateIndexReady {
	c := x.core.derive()
	c.keys = append(append(c.keys, first), more...)
	return &CreateIndexReady{core: c}
}

// OnColumns gives the keys as plain columns, at least one, and so completes
// the statement: OnColumns(a, b) is On(IndexKey(a), IndexKey(b)), the same
// SQL and the same description. It takes columns of any Go type in one call,
// as PRIMARY KEY does. A key with a direction, an operator class or NULLS
// placement, and an expression key, is written with On; On is not widened to
// take a bare column because the column type lives in a layer below ddl and
// cannot implement IndexElement, and a parameter type both satisfy would also
// accept anything else with a name.
func (x *CreateIndexQuery) OnColumns(first ddl.ColumnRef, more ...ddl.ColumnRef) *CreateIndexReady {
	c := x.core.derive()
	for _, r := range append([]ddl.ColumnRef{first}, more...) {
		c.keys = append(c.keys, columnKey{r})
	}
	return &CreateIndexReady{core: c}
}

// columnKey is a plain column key, what OnColumns makes of each column. It is
// a type of its own rather than IndexKeyElem because a ddl.ColumnRef carries
// no Go type to instantiate IndexKeyElem with.
type columnKey struct{ ref ddl.ColumnRef }

// WriteIndexElement renders the column's bare name.
func (k columnKey) WriteIndexElement(b *strings.Builder, a *sqlb.Args) {
	if k.ref == nil || k.ref.Name() == "" {
		a.Fail(ddl.ErrNotAColumn)
		return
	}
	b.WriteString(a.Dialect().QuoteIdent(k.ref.Name()))
}

// IndexColumns is the column itself, or nothing for a value that is not a
// column, which WriteIndexElement refuses with ddl.ErrNotAColumn rather than
// the table check reporting it as another table's column.
func (k columnKey) IndexColumns() []ddl.ColumnRef {
	if k.ref == nil || k.ref.Name() == "" {
		return nil
	}
	return []ddl.ColumnRef{k.ref}
}

func (k columnKey) describeKey() (string, schema.KeyOrder, bool) {
	if k.ref == nil {
		return "", schema.KeyOrder{}, false
	}
	return k.ref.Name(), schema.KeyOrder{}, true
}

// Unique makes the index refuse duplicate keys.
func (x *CreateIndexReady) Unique() *CreateIndexReady {
	c := x.core.derive()
	c.unique = true
	return &CreateIndexReady{core: c}
}

// IfNotExists makes creating an existing index a no-op. It checks the name
// only: an index of that name on other columns is left as it is.
func (x *CreateIndexReady) IfNotExists() *CreateIndexReady {
	c := x.core.derive()
	c.ifNotExists = true
	return &CreateIndexReady{core: c}
}

// Concurrently builds the index without blocking writes. Postgres refuses it
// inside a transaction, so the Statement is marked non-transactional and a
// runner must execute it on its own; a failed concurrent build leaves an
// invalid index that must be dropped before it is tried again.
func (x *CreateIndexReady) Concurrently() *CreateIndexReady {
	c := x.core.derive()
	c.concurrently = true
	return &CreateIndexReady{core: c}
}

// Using picks the access method; btree when not given.
func (x *CreateIndexReady) Using(m IndexMethod) *CreateIndexReady {
	c := x.core.derive()
	c.method = m
	return &CreateIndexReady{core: c}
}

// Include adds non-key columns, so a query reading only those is answered from
// the index alone.
func (x *CreateIndexReady) Include(cols ...ddl.ColumnRef) *CreateIndexReady {
	c := x.core.derive()
	c.include = append(c.include, cols...)
	return &CreateIndexReady{core: c}
}

// With sets storage parameters.
func (x *CreateIndexReady) With(ps ...IndexParam) *CreateIndexReady {
	c := x.core.derive()
	c.params = append(c.params, ps...)
	return &CreateIndexReady{core: c}
}

// Where makes the index partial: only rows matching p are indexed, and a query
// uses it only when its own filter implies p.
func (x *CreateIndexReady) Where(p sqlb.Predicate) *CreateIndexReady {
	c := x.core.derive()
	c.where, c.hasWhere = p, true
	return &CreateIndexReady{core: c}
}

// NullsNotDistinct makes a unique index treat NULLs as equal. Postgres 15 or
// later. Describe reports it, so contrib/migrate's duplicate check counts
// NULL keys before the build, and contrib/vet compares it.
func (x *CreateIndexReady) NullsNotDistinct() *CreateIndexReady {
	c := x.core.derive()
	c.nullsND = true
	return &CreateIndexReady{core: c}
}

// Named is the same index under the name ix gives: the same table, keys,
// options and predicate, only the name changed, so a tool that changes an
// index without leaving the table without one builds the new definition
// beside the old under a temporary name, drops the old and renames the new
// into place, all from the one declaration. CREATE INDEX writes the name
// alone, the index going to its table's schema, so ix.Schema is not read.
func (x *CreateIndexReady) Named(ix Index) *CreateIndexReady {
	c := x.core.derive()
	c.ix = ix
	return &CreateIndexReady{core: c}
}

// Build renders the statement.
func (x *CreateIndexReady) Build() (ddl.Script, error) {
	c := x.core
	for _, k := range c.keys {
		for _, r := range k.IndexColumns() {
			if !onTable(r, c.t) {
				return nil, ddl.ErrForeignColumn
			}
		}
	}
	for _, r := range c.include {
		if r.Name() == "" {
			return nil, ddl.ErrNotAColumn
		}
		if !onTable(r, c.t) {
			return nil, ddl.ErrForeignColumn
		}
	}
	s, err := buildOne(c.ix.Name, !c.concurrently, func(a *sqlb.Args) string {
		d := a.Dialect()
		var b strings.Builder
		b.WriteString(kwCreateIndex)
		if c.unique {
			b.Reset()
			b.WriteString(kwCreateUnique)
		}
		if c.concurrently {
			b.WriteString(" " + kwConcurrently)
		}
		b.WriteString(ifNotExists(c.ifNotExists) + " " + d.QuoteIdent(c.ix.Name) + " " + kwOn)
		if c.onlyTable {
			b.WriteString(" " + kwOnly)
		}
		b.WriteString(" " + c.t.Qualified(d))
		if c.method != "" {
			b.WriteString(" " + kwUsing + " " + d.QuoteIdent(string(c.method)))
		}
		b.WriteString(" (")
		for i, k := range c.keys {
			if i > 0 {
				b.WriteString(", ")
			}
			k.WriteIndexElement(&b, a)
		}
		b.WriteString(")")
		if len(c.include) > 0 {
			b.WriteString(" " + kwInclude + " " + quoteCols(a, c.include))
		}
		if c.nullsND {
			b.WriteString(" " + kwNullsNotDistinct)
		}
		if len(c.params) > 0 {
			ps := make([]string, len(c.params))
			for i, p := range c.params {
				if p.name == "" {
					a.Fail(ddl.ErrZeroValue)
				}
				ps[i] = d.QuoteIdent(p.name) + " = " + a.Literal(p.value)
			}
			b.WriteString(" " + kwWith + " (" + strings.Join(ps, ", ") + ")")
		}
		if c.hasWhere {
			b.WriteString(" " + kwWhere + " " + predicateSQL(a, c.where))
		}
		return b.String()
	})
	return s, err
}

// CarriedIndexOf marks the index as Postgres's, so CreateTable(t).Index takes it
// and another engine's CREATE TABLE does not compile with it.
func (*CreateIndexReady) CarriedIndexOf(Dialect) {}

// IndexName is the index's name, which a CREATE TABLE carrying it checks is
// not carried twice.
func (x *CreateIndexReady) IndexName() string { return x.core.ix.Name }

// ClauseTable is the table the index is on, which a CREATE TABLE carrying it
// checks against its own.
func (x *CreateIndexReady) ClauseTable() sqlb.Table { return x.core.t }

// NamedColumns is every column the index names, its column keys and INCLUDE
// columns, which a CREATE TABLE carrying it checks it defines.
func (x *CreateIndexReady) NamedColumns() []ddl.ColumnRef {
	var out []ddl.ColumnRef
	for _, k := range x.core.keys {
		out = append(out, k.IndexColumns()...)
	}
	return append(out, x.core.include...)
}

// ErrConcurrentIfNotExists is returned by Build for a CREATE TABLE that is
// IfNotExists carrying an index built Concurrently. The table would make it
// CREATE INDEX CONCURRENTLY IF NOT EXISTS, and a concurrent build that fails
// leaves an INVALID index of that name behind, which IF NOT EXISTS then finds
// and skips on every later run without a word, measured on Postgres 17. Build
// a concurrent index on its own, where a runner can see the invalid index and
// drop it, or carry it without Concurrently.
var ErrConcurrentIfNotExists = errors.New("sqlb/pg: a concurrent index carried by an IF NOT EXISTS table would skip a failed build's invalid index")

// BuildIndex renders the index for a CREATE TABLE carrying it, with IF NOT
// EXISTS when ifNotExists is true, which the table passes when it is itself
// IfNotExists, or when the index asked for it. A Concurrently index fails
// with ErrConcurrentIfNotExists when ifNotExists is true. A nil index fails
// with ddl.ErrZeroValue rather than panicking.
func (x *CreateIndexReady) BuildIndex(ifNotExists bool) (ddl.Script, error) {
	if x == nil {
		return nil, ddl.ErrZeroValue
	}
	if ifNotExists && x.core.concurrently {
		return nil, ErrConcurrentIfNotExists
	}
	if ifNotExists {
		return x.IfNotExists().Build()
	}
	return x.Build()
}

// predicateSQL renders a partial index's predicate with its columns bare, as
// CREATE INDEX writes it and as Describe reports it.
func predicateSQL(a *sqlb.Args, p sqlb.Predicate) string {
	return a.Bare(func() string {
		var w strings.Builder
		p.WriteSQL(&w, a)
		return w.String()
	})
}

// keyDescriber is an index key that can say which column it is and how it is
// sorted; an expression key reports ok false.
type keyDescriber interface {
	describeKey() (column string, order schema.KeyOrder, ok bool)
}

// keyCollation is the collation the key states, empty for none.
func (k IndexKeyElem[T]) keyCollation() string {
	if k.collation.Schema != "" {
		return k.collation.Schema + "." + k.collation.Name
	}
	return k.collation.Name
}

// keyCollator is an index key that may state a collation of its own.
type keyCollator interface {
	keyCollation() string
}

// keyCollations is the collation each of keys states, or nil when none
// states one, as Describe reports them.
func keyCollations(keys []IndexElement) []string {
	var out []string
	for i, k := range keys {
		c, ok := k.(keyCollator)
		if !ok || c.keyCollation() == "" {
			continue
		}
		if out == nil {
			out = make([]string, len(keys))
		}
		out[i] = c.keyCollation()
	}
	return out
}

// keyOpClass is the operator class the key names, empty for none.
func (k IndexKeyElem[T]) keyOpClass() string { return k.opclass }

// keyOpClasser is an index key that may name an operator class.
type keyOpClasser interface {
	keyOpClass() string
}

// keyOpClasses is the operator class each of keys names, or nil when none
// names one, as Describe reports them.
func keyOpClasses(keys []IndexElement) []schema.OpClass {
	var out []schema.OpClass
	for i, k := range keys {
		c, ok := k.(keyOpClasser)
		if !ok || c.keyOpClass() == "" {
			continue
		}
		if out == nil {
			out = make([]schema.OpClass, len(keys))
		}
		out[i].Name = c.keyOpClass()
	}
	return out
}

func (k IndexKeyElem[T]) describeKey() (string, schema.KeyOrder, bool) {
	if k.isExpr {
		return "", schema.KeyOrder{}, false
	}
	return k.e.Name(), schema.KeyOrder{Direction: schema.Direction(k.dir), Nulls: schema.NullsOrder(k.nulls)}, true
}

// Describe is the schema.Index this statement creates: its name, key columns,
// uniqueness, each key's direction and NULLS placement, and the predicate of a
// partial index as Build writes it. It is what a library lists in its table's
// description, so the description and the CREATE INDEX cannot disagree and
// vet.CheckTables verifies the index, its order and its predicate.
//
// Orders is set for every key, a key given no direction stating none,
// Collations when a key states a collation of its own (Collate), and
// NullsNotDistinct when the index is (NullsNotDistinct). Method is always set,
// btree for an index that names none, with the INCLUDE columns and the
// operator class of each key that names one. Storage parameters and an
// operator class's own are not described, because schema.Index has no place
// for them. An expression key is ddl.ErrNotDescribable. A statement Build
// refuses is not described: the error is Build's.
func (x *CreateIndexReady) Describe() (schema.Index, error) {
	if _, err := x.Build(); err != nil {
		return schema.Index{}, err
	}
	c := x.core
	ix := schema.Index{Name: c.ix.Name, Unique: c.unique, NullsNotDistinct: c.nullsND, Method: string(c.method), OpClasses: keyOpClasses(c.keys)}
	if ix.Method == "" {
		ix.Method = string(BTree)
	}
	if len(c.include) > 0 {
		ix.Include = names(c.include)
	}
	for _, k := range c.keys {
		d, ok := k.(keyDescriber)
		if !ok {
			return schema.Index{}, ddl.ErrNotDescribable
		}
		col, order, ok := d.describeKey()
		if !ok {
			return schema.Index{}, ddl.ErrNotDescribable
		}
		ix.Columns = append(ix.Columns, col)
		ix.Orders = append(ix.Orders, order)
	}
	ix.Collations = keyCollations(c.keys)
	if c.hasWhere {
		a := sqlb.NewInlineArgs(Dialect{})
		ix.Where = predicateSQL(a, c.where)
		if err := a.Err(); err != nil {
			return schema.Index{}, err
		}
	}
	return ix, nil
}

// UniqueKey is the key this unique index refuses two rows of. It is
// ddl.ErrNotDescribable for an index that is not unique or has a key with
// an operator class, which may call two values equal that = does not,
// and Build's error for a statement Build refuses.
func (x *CreateIndexReady) UniqueKey() (ddl.UniqueKey, error) {
	if _, err := x.Build(); err != nil {
		return ddl.UniqueKey{}, err
	}
	c := x.core
	if !c.unique {
		return ddl.UniqueKey{}, ddl.ErrNotDescribable
	}
	a := sqlb.NewInlineArgs(Dialect{})
	key := ddl.UniqueKey{Exprs: make([]string, len(c.keys)), NullsNotDistinct: c.nullsND}
	for i, k := range c.keys {
		r, ok := k.(keyReader)
		if !ok || !r.readKey(a, &key.Exprs[i]) {
			return ddl.UniqueKey{}, ddl.ErrNotDescribable
		}
	}
	if c.hasWhere {
		key.Where = predicateSQL(a, c.where)
	}
	return key, a.Err()
}

// keyReader is an index key that can write how a row's value for it is read,
// and say whether two rows have one key exactly when they read the same.
type keyReader interface {
	readKey(a *sqlb.Args, sql *string) bool
}

// writtenKey is key k as CREATE INDEX writes it.
func writtenKey(a *sqlb.Args, k IndexElement) string {
	var b strings.Builder
	k.WriteIndexElement(&b, a)
	return b.String()
}

func (k columnKey) readKey(a *sqlb.Args, sql *string) bool {
	*sql = writtenKey(a, k)
	return true
}

func (k IndexKeyElem[T]) readKey(a *sqlb.Args, sql *string) bool {
	k.dir, k.nulls = "", ""
	*sql = writtenKey(a, k)
	return !k.opclassSet
}

// onTable reports whether a column belongs to t, by schema and name.
func onTable(r ddl.ColumnRef, t sqlb.Table) bool {
	return r.Table().Name == t.Name && r.Table().Schema == t.Schema
}

// RenameIndexStatement is ALTER INDEX ... RENAME TO.
type RenameIndexStatement struct {
	from, to Index
	ifExists bool
}

// RenameIndex renames an index; its schema is unchanged.
func RenameIndex(from, to Index) *RenameIndexStatement {
	return &RenameIndexStatement{from: from, to: to}
}

// IfExists makes renaming a missing index a no-op.
func (x *RenameIndexStatement) IfExists() *RenameIndexStatement {
	c := *x
	c.ifExists = true
	return &c
}

// Build renders the statement.
func (x *RenameIndexStatement) Build() (ddl.Script, error) {
	if x.to.Name == "" {
		return nil, ErrEmptyName
	}
	return buildOne(x.from.Name, true, func(a *sqlb.Args) string {
		d := a.Dialect()
		return kwAlterIndex + ifExists(x.ifExists) + " " + qualified(d, x.from.Schema, x.from.Name) + " " + kwRenameTo + " " + d.QuoteIdent(x.to.Name)
	})
}

// DropIndexStatement is DROP INDEX.
type DropIndexStatement struct {
	ixs                             []Index
	ifExists, concurrently, cascade bool
}

// DropIndex drops one or more indexes, one statement each, since DROP INDEX
// CONCURRENTLY takes one index.
func DropIndex(first Index, more ...Index) *DropIndexStatement {
	return &DropIndexStatement{ixs: append([]Index{first}, more...)}
}

// IfExists makes dropping a missing index a no-op.
func (x *DropIndexStatement) IfExists() *DropIndexStatement {
	c := *x
	c.ixs = slices.Clone(x.ixs)
	c.ifExists = true
	return &c
}

// Concurrently drops without blocking reads and writes; not in a transaction.
func (x *DropIndexStatement) Concurrently() *DropIndexStatement {
	c := *x
	c.ixs = slices.Clone(x.ixs)
	c.concurrently = true
	return &c
}

// Cascade also drops what depends on the index, a constraint using it.
func (x *DropIndexStatement) Cascade() *DropIndexStatement {
	c := *x
	c.ixs = slices.Clone(x.ixs)
	c.cascade = true
	return &c
}

// Build renders one statement per index.
func (x *DropIndexStatement) Build() (ddl.Script, error) {
	if len(x.ixs) == 0 {
		return nil, ddl.ErrZeroValue
	}
	var out ddl.Script
	for _, ix := range x.ixs {
		s, err := buildOne(ix.Name, !x.concurrently, func(a *sqlb.Args) string {
			kw := kwDropIndex
			if x.concurrently {
				kw += " " + kwConcurrently
			}
			return kw + ifExists(x.ifExists) + " " + qualified(a.Dialect(), ix.Schema, ix.Name) + cascade(x.cascade)
		})
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	return out, nil
}

// The object kinds COMMENT ON writes, one per Commentable. A closed set, so
// each is a constant rather than a literal at its commentTarget: the kind is
// grammar, and a misspelling here would reach the server as a syntax error in
// SQL the caller never wrote.
const (
	kwObjIndex            = "INDEX"
	kwObjSchema           = "SCHEMA"
	kwObjExtension        = "EXTENSION"
	kwObjType             = "TYPE"
	kwObjTable            = "TABLE"
	kwObjColumn           = "COLUMN"
	kwObjConstraint       = "CONSTRAINT"
	kwObjPolicy           = "POLICY"
	kwObjDomain           = "DOMAIN"
	kwObjCollation        = "COLLATION"
	kwObjStatistics       = "STATISTICS"
	kwObjFunction         = "FUNCTION"
	kwObjTrigger          = "TRIGGER"
	kwObjView             = "VIEW"
	kwObjMaterializedView = "MATERIALIZED VIEW"
	kwObjSequence         = "SEQUENCE"
)

// Commentable is a declared object COMMENT ON can name. The object kind comes
// from the Go type, so the statement cannot say INDEX of a table; the set is
// closed to this package's object values and the two constructors below.
type Commentable interface {
	commentTarget(d sqlb.Dialect) (kind, qualified, bare string, err error)
}

func (ix Index) commentTarget(d sqlb.Dialect) (string, string, string, error) {
	return kwObjIndex, qualified(d, ix.Schema, ix.Name), ix.Name, nil
}
func (s Schema) commentTarget(d sqlb.Dialect) (string, string, string, error) {
	return kwObjSchema, d.QuoteIdent(s.Name), s.Name, nil
}
func (e Extension) commentTarget(d sqlb.Dialect) (string, string, string, error) {
	return kwObjExtension, d.QuoteIdent(e.Name), e.Name, nil
}
func (e Enum[T]) commentTarget(d sqlb.Dialect) (string, string, string, error) {
	return kwObjType, qualified(d, e.Schema, e.Name), e.Name, nil
}

type tableTarget struct{ t sqlb.Table }

func (x tableTarget) commentTarget(d sqlb.Dialect) (string, string, string, error) {
	return kwObjTable, x.t.Qualified(d), x.t.Name, nil
}

type columnTarget struct{ c ddl.ColumnRef }

func (x columnTarget) commentTarget(d sqlb.Dialect) (string, string, string, error) {
	return kwObjColumn, x.c.Table().Qualified(d) + "." + d.QuoteIdent(x.c.Name()), x.c.Name(), nil
}

// CommentQuery is COMMENT ON an object with no text yet, which has no Build.
type CommentQuery struct{ target Commentable }

// CommentOn starts a comment on a declared object: an Index, a Schema, an
// Extension or an Enum.
func CommentOn(o Commentable) *CommentQuery { return &CommentQuery{target: o} }

// CommentOnConstraint starts a comment on a declared table constraint:
// COMMENT ON CONSTRAINT name ON table.
func CommentOnConstraint(c TableConstraint) *CommentQuery {
	return &CommentQuery{target: constraintTarget{c}}
}

type constraintTarget struct{ c TableConstraint }

func (x constraintTarget) commentTarget(d sqlb.Dialect) (string, string, string, error) {
	if !x.c.Valid() {
		return kwObjConstraint, "", "", nil
	}
	return kwObjConstraint, d.QuoteIdent(x.c.Name) + " " + kwOn + " " + x.c.Table.Qualified(d), x.c.Name, nil
}

// CommentOnTable starts a comment on a table.
func CommentOnTable(t sqlb.Table) *CommentQuery { return &CommentQuery{target: tableTarget{t}} }

// CommentOnColumn starts a comment on a column.
func CommentOnColumn[T any](c sqlb.Expr[T]) *CommentQuery {
	return &CommentQuery{target: columnTarget{c}}
}

// CommentStatement is a complete COMMENT ON.
type CommentStatement struct {
	target Commentable
	text   *string
}

// Is sets the comment. The text is written as a literal by the dialect, so
// quotes and backslashes are stored exactly.
func (x *CommentQuery) Is(text string) *CommentStatement {
	return &CommentStatement{target: x.target, text: &text}
}

// IsNull removes the comment.
func (x *CommentQuery) IsNull() *CommentStatement { return &CommentStatement{target: x.target} }

// Build renders the statement.
func (x *CommentStatement) Build() (ddl.Script, error) {
	if x.target == nil {
		return nil, ddl.ErrZeroValue
	}
	kind, name, bare, err := x.target.commentTarget(Dialect{})
	if err != nil {
		return nil, err
	}
	if _, ok := x.target.(columnTarget); ok && bare == "" {
		return nil, ddl.ErrNotAColumn
	}
	return buildOne(bare, true, func(a *sqlb.Args) string { return commentSQL(a, kind, name, x.text) })
}

// commentSQL is COMMENT ON kind name IS text, the one spelling the statement
// and the comment clauses of CREATE TABLE share. A nil text is NULL, which
// removes the comment; any other is written as a literal by the dialect, so
// quotes and backslashes are stored exactly.
func commentSQL(a *sqlb.Args, kind, name string, text *string) string {
	v := kwNull
	if text != nil {
		v = a.Literal(*text)
	}
	return kwComment + " " + kind + " " + name + " " + kwIs + " " + v
}

// TableComment declares the table's comment where the table is declared, on
// its CREATE TABLE. Postgres has no inline form, so the statement writes
// COMMENT ON TABLE right after itself, in the same Script (ddl.PositionAfter),
// and describes the table's Comment as text: the comment is created with the
// table, and contrib/migrate, which compares the description with the live
// database, sets it again when the declaration changes. It is the statement
// CommentOnTable(t).Is(text) builds, written by the same code.
//
// It takes the table because the statement it writes names it, as
// CommentOnTable does; mysql.TableComment, an inline option, does not need
// to. t must be the CREATE TABLE's own table, which Build checks, failing
// with ddl.ErrForeignColumn for another and ErrEmptyName for one with no
// name.
func TableComment(t sqlb.Table, text string) TableClause {
	return commentClause{target: tableTarget{t}, table: t, text: text}
}

// ColumnComment declares a column's comment on its table's CREATE TABLE,
// which writes COMMENT ON COLUMN right after itself, in the same Script
// (ddl.PositionAfter), and describes the column's Comment as text. It is the
// statement CommentOnColumn(col).Is(text) builds, written by the same code.
// The column must be one the statement defines: Build fails with
// ddl.ErrUnknownColumn otherwise, and with ddl.ErrForeignColumn for a column
// of another table.
func ColumnComment[T any](col sqlb.Expr[T], text string) TableClause {
	return commentClause{target: columnTarget{col}, table: col.Table(), column: col, text: text}
}

// commentClause is TableComment's and ColumnComment's clause: a statement of
// its own after the CREATE TABLE, naming the table it is about so the
// statement can check it is its own, and the column, for a column comment,
// so it can check the column is defined.
type commentClause struct {
	// target is the table or the column, as CommentOnTable and
	// CommentOnColumn hold it.
	target Commentable
	// table is the table the comment is on, the column's for a column.
	table sqlb.Table
	// column is the column, nil for a table comment.
	column ddl.ColumnRef
	// text is the comment.
	text string
}

// Position is after the CREATE TABLE: Postgres has no inline comment.
func (commentClause) Position() ddl.Position { return ddl.PositionAfter }

// WriteSQL writes the whole COMMENT ON statement.
func (c commentClause) WriteSQL(b *strings.Builder, a *sqlb.Args) {
	kind, name, bare, err := c.target.commentTarget(a.Dialect())
	switch {
	case err != nil:
		a.Fail(err)
		return
	case bare == "":
		a.Fail(ErrEmptyName)
		return
	}
	b.WriteString(commentSQL(a, kind, name, &c.text))
}

// ClauseTable is the table the comment is on, which CREATE TABLE checks is
// its own.
func (c commentClause) ClauseTable() sqlb.Table { return c.table }

// NamedColumns is the commented column, which CREATE TABLE checks it
// defines; a table comment names none.
func (c commentClause) NamedColumns() []ddl.ColumnRef {
	if c.column == nil {
		return nil
	}
	return []ddl.ColumnRef{c.column}
}

// DescribeInto sets the table's comment, or the commented column's.
func (c commentClause) DescribeInto(t *schema.Table) {
	if c.column == nil {
		t.Comment = c.text
		return
	}
	for i := range t.Columns {
		if t.Columns[i].Name == c.column.Name() {
			t.Columns[i].Comment = c.text
		}
	}
}

// TableClauseOf marks the clause as Postgres's.
func (commentClause) TableClauseOf(Dialect) {}
