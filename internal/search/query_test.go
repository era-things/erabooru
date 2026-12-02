package search

import "testing"

func TestParseClauses(t *testing.T) {
	t.Parallel()

	got := parseClauses("animal -cat width>=300 format=webp type=video ignored~value")
	want := []clause{
		{value: "animal"},
		{value: "cat", negative: true},
		{field: "width", op: ">=", value: "300"},
		{field: "format", op: "=", value: "webp"},
		{field: "type", op: "=", value: "video"},
		{value: "ignored~value"},
	}

	if len(got) != len(want) {
		t.Fatalf("expected %d clauses, got %d: %#v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("clause %d: expected %#v, got %#v", i, want[i], got[i])
		}
	}
}

func TestWhereSQLIgnoresInvalidFields(t *testing.T) {
	t.Parallel()

	where, args := WhereSQL("cat -dog unknown=thing width=not-a-number", 1)
	if len(args) != 2 || args[0] != "cat" || args[1] != "dog" {
		t.Fatalf("expected only tag arguments, got %v", args)
	}
	if where != `EXISTS (SELECT 1 FROM media_tag mt WHERE mt.media_id = m.id AND mt.tag_id = (SELECT id FROM tag WHERE name = $1)) AND NOT (EXISTS (SELECT 1 FROM media_tag mt WHERE mt.media_id = m.id AND mt.tag_id = (SELECT id FROM tag WHERE name = $2)))` {
		t.Fatalf("unexpected where SQL: %s", where)
	}
}

func TestWhereSQLContradictionCompilesToFalse(t *testing.T) {
	t.Parallel()

	where, args := WhereSQL("cat width>=100 -cat", 1)
	if where != "FALSE" || len(args) != 0 {
		t.Fatalf("expected FALSE with no args, got where=%q args=%v", where, args)
	}
}
