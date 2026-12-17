package sqlbtest

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb"
)

// Docs is the table the json_document case works against: a column that
// stores a document, written with SetJSON and read with bind.JSON.
var Docs = sqlb.Table{Name: "sqlb_conformance_doc", Alias: "d"}

// Columns of Docs. Doc is the engine's preferred JSON type and DocJSON its
// plain JSON type where it has two (jsonb and json on Postgres); elsewhere both
// are the one JSON type. Both are nullable.
var (
	DocID   = sqlb.Col[int64](Docs, "id")
	Doc     = sqlb.Col[*Document](Docs, "doc")
	DocJSON = sqlb.Col[*Document](Docs, "doc_json")
	// DocMap is Doc read as a map, for the row whose document is the JSON
	// text null rather than SQL NULL.
	DocMap = sqlb.Col[map[string]any](Docs, "doc")
)

// Document is what the json_document case stores: nested fields, a slice, a
// map, a pointer, and strings that need escaping in JSON and in SQL.
type Document struct {
	Title  string            `json:"title"`
	Owner  DocumentOwner     `json:"owner"`
	Scores []int64           `json:"scores"`
	Labels map[string]string `json:"labels"`
	Parent *DocumentOwner    `json:"parent,omitempty"`
}

// DocumentOwner is a nested object inside a Document.
type DocumentOwner struct {
	Email string   `json:"email"`
	Tags  []string `json:"tags"`
}

func caseJSONDocument(t *testing.T, c Config) {
	ctx := context.Background()
	full := &Document{
		Title:  `quote " backslash \ percent % naïve`,
		Owner:  DocumentOwner{Email: "alice@example.com", Tags: []string{"admin", "ops"}},
		Scores: []int64{1, -2, 9007199254740993},
		Labels: map[string]string{"env": "prod", "tier": "gold"},
		Parent: &DocumentOwner{Email: "bob@example.com"},
	}
	// 1: a document in both columns; 2: SQL NULL in both; 3: the JSON text
	// null, written from a nil map, which is a value and not SQL NULL.
	exec(t, c, sqlb.NewInsert(c.Dialect).Into(Docs).Row(
		sqlb.Set(DocID, 1), sqlb.SetJSON(Doc, full), sqlb.SetJSON(DocJSON, full)))
	exec(t, c, sqlb.NewInsert(c.Dialect).Into(Docs).Row(
		sqlb.Set(DocID, 2), sqlb.SetJSON(Doc, (*Document)(nil)), sqlb.SetJSON(DocJSON, (*Document)(nil))))
	exec(t, c, sqlb.NewInsert(c.Dialect).Into(Docs).Row(
		sqlb.Set(DocID, 3), sqlb.SetJSON(DocMap, map[string]any(nil)), sqlb.SetJSON(DocJSON, (*Document)(nil))))

	// SQL NULL and JSON null stay apart on every engine: only row 2 IS NULL.
	var n int64
	if err := one(t, c, sqlb.NewSelect(c.Dialect).Columns(sqlb.Bind(sqlb.Count(), &n)).
		From(Docs).Where(sqlb.IsNull(Doc))); err != nil || n != 1 {
		t.Fatalf("rows whose doc IS NULL: %d, %v; want 1 (row 2 only)", n, err)
	}

	read := func() map[int64][2]*Document {
		t.Helper()
		got := map[int64][2]*Document{}
		var id int64
		var doc, plain *Document
		q, err := sqlb.NewSelect(c.Dialect).
			Columns(sqlb.Bind(DocID, &id), sqlb.JSON(Doc, &doc), sqlb.JSON(DocJSON, &plain)).
			From(Docs).Order(sqlb.OrderBy(DocID, sqlb.SortAsc)).Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if err := sqlb.Each(ctx, c.DB, q, func() error {
			got[id] = [2]*Document{doc, plain}
			return nil
		}); err != nil {
			t.Fatalf("Each: %v", err)
		}
		return got
	}

	got := read()
	if len(got) != 3 {
		t.Fatalf("read %d rows, want 3", len(got))
	}
	for i, d := range got[1] {
		if !reflect.DeepEqual(d, full) {
			t.Errorf("row 1 column %d: got %+v, want %+v", i, d, full)
		}
	}
	// Rows 2 and 3 come after row 1 through the same pointers, so this is also
	// the check that a NULL or a JSON null leaves nothing of the row before.
	for _, id := range []int64{2, 3} {
		if got[id][0] != nil || got[id][1] != nil {
			t.Errorf("row %d: got %+v, want nil documents", id, got[id])
		}
	}

	var m map[string]any
	if err := one(t, c, sqlb.NewSelect(c.Dialect).Columns(sqlb.JSON(DocMap, &m)).
		From(Docs).Where(sqlb.Eq(DocID, 3))); err != nil || m != nil {
		t.Fatalf("row 3 as a map: %v, %v; want the nil map JSON null decodes to", m, err)
	}

	// An UPDATE writes a document over SQL NULL and SQL NULL over a document.
	changed := &Document{Title: "second", Scores: []int64{}, Labels: map[string]string{}}
	exec(t, c, sqlb.NewUpdate(c.Dialect).Table(Docs).
		Set(sqlb.SetJSON(Doc, changed)).Where(sqlb.Eq(DocID, 2)))
	exec(t, c, sqlb.NewUpdate(c.Dialect).Table(Docs).
		Set(sqlb.SetJSON(DocJSON, (*Document)(nil))).Where(sqlb.Eq(DocID, 1)))
	got = read()
	if !reflect.DeepEqual(got[2][0], changed) {
		t.Errorf("row 2 after UPDATE: got %+v, want %+v", got[2][0], changed)
	}
	if !reflect.DeepEqual(got[1][0], full) || got[1][1] != nil {
		t.Errorf("row 1 after UPDATE: got %s, want the document and NULL", fmt.Sprint(got[1]))
	}
}
