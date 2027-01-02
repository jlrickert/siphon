package siphon

import (
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func testInventory() *engine.Inventory {
	table := func(name string, pk []string, columns ...string) engine.Table {
		t := engine.Table{Object: engine.Object{Name: name}, PrimaryKey: pk}
		for _, column := range columns {
			t.Columns = append(t.Columns, engine.Column{Name: column})
		}
		return t
	}
	return &engine.Inventory{
		Tables: []engine.Table{
			table("customers", []string{"id"}, "id", "created_at"),
			table("log_access", nil, "line", "at"),
			table("log_error", nil, "line"),
			table("order_items", []string{"id"}, "id", "order_id"),
			table("orders", []string{"id"}, "id", "created_at", "placed_at"),
		},
		Views:    []engine.Object{{Name: "order_totals"}, {Name: "top_customers"}},
		Routines: []engine.Routine{{Object: engine.Object{Name: "cancel_order"}, Type: engine.Procedure}},
		Triggers: []engine.Trigger{
			{Object: engine.Object{Name: "trg_items"}, Table: engine.Object{Name: "order_items"}},
			{Object: engine.Object{Name: "trg_log"}, Table: engine.Object{Name: "log_access"}},
		},
		Events: []engine.Object{{Name: "nightly"}},
	}
}

func tableNames(spec engine.Spec) []string {
	var names []string
	for _, work := range spec.Tables {
		names = append(names, work.Table.String())
	}
	return names
}

func viewNames(spec engine.Spec) []string {
	var names []string
	for _, view := range spec.Views {
		names = append(names, view.Name)
	}
	return names
}

var withOthers = engine.Caps{Others: true}

func resolve(sel Selection, rows Rows, content engine.Content) (engine.Spec, []engine.Notice, error) {
	return resolveSpec(testInventory(), sel, rows, content, withOthers)
}

func noticeTexts(notices []engine.Notice) []string {
	var texts []string
	for _, n := range notices {
		texts = append(texts, n.Text)
	}
	return texts
}

func TestResolveSpec_WholeDatabase(t *testing.T) {
	t.Parallel()
	for _, sel := range []Selection{nil, Objects{}} {
		spec, notices, err := resolve(sel, Rows{}, engine.ContentAll)
		require.NoError(t, err)
		require.Empty(t, notices)
		require.Equal(t, []string{"customers", "log_access", "log_error", "order_items", "orders"}, tableNames(spec))
		require.Equal(t, []string{"order_totals", "top_customers"}, viewNames(spec))
		require.Len(t, spec.Routines, 1)
		require.Len(t, spec.Events, 1)
		require.Len(t, spec.Triggers, 2)
		require.True(t, spec.Others)
		require.Equal(t, engine.ContentAll, spec.Content)
	}
	// An engine with nothing besides routines has no others to take.
	spec, _, err := resolveSpec(testInventory(), nil, Rows{}, engine.ContentAll, engine.Caps{})
	require.NoError(t, err)
	require.False(t, spec.Others)
}

func TestResolveSpec_NamedTablesStayScoped(t *testing.T) {
	t.Parallel()
	spec, _, err := resolve(Objects{Tables: []string{"orders", "order_items"}}, Rows{}, engine.ContentAll)
	require.NoError(t, err)
	require.Equal(t, []string{"order_items", "orders"}, tableNames(spec))
	require.Empty(t, spec.Views)
	require.Empty(t, spec.Routines)
	require.Empty(t, spec.Events)
	require.False(t, spec.Others)
	// Triggers follow their tables.
	require.Len(t, spec.Triggers, 1)
	require.Equal(t, "trg_items", spec.Triggers[0].Name)

	spec, _, err = resolve(Objects{Tables: []string{"orders"}, Views: IncludeYes, Routines: IncludeYes, Events: IncludeYes}, Rows{}, engine.ContentAll)
	require.NoError(t, err)
	require.Len(t, spec.Views, 2)
	require.Len(t, spec.Routines, 1)
	require.Len(t, spec.Events, 1)

	spec, _, err = resolve(Objects{Tables: []string{"order_items"}, Triggers: IncludeNo}, Rows{}, engine.ContentAll)
	require.NoError(t, err)
	require.Empty(t, spec.Triggers)
}

func TestResolveSpec_Patterns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		sel        Objects
		wantTables []string
		wantViews  []string
	}{
		{"glob", Objects{Tables: []string{"log_*"}}, []string{"log_access", "log_error"}, nil},
		{"regex", Objects{Tables: []string{"/^order/"}}, []string{"order_items", "orders"}, []string{"order_totals"}},
		{"a pattern can name a view", Objects{Tables: []string{"orders", "order_totals"}}, []string{"orders"}, []string{"order_totals"}},
		{"exclude alone keeps the rest", Objects{Exclude: []string{"log_*", "top_customers"}},
			[]string{"customers", "order_items", "orders"}, []string{"order_totals"}},
		{"exclude wins", Objects{Tables: []string{"/^order/"}, Exclude: []string{"order_items", "order_totals"}}, []string{"orders"}, nil},
		{"views skipped", Objects{Views: IncludeNo}, []string{"customers", "log_access", "log_error", "order_items", "orders"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec, _, err := resolve(tt.sel, Rows{}, engine.ContentAll)
			require.NoError(t, err)
			require.Equal(t, tt.wantTables, tableNames(spec))
			require.Equal(t, tt.wantViews, viewNames(spec))
		})
	}
}

func TestResolveSpec_TriggersOnViews(t *testing.T) {
	t.Parallel()
	inv := testInventory()
	inv.Triggers = append(inv.Triggers, engine.Trigger{Object: engine.Object{Name: "trg_totals"}, Table: engine.Object{Name: "order_totals"}})
	triggers := func(sel Selection) []string {
		t.Helper()
		spec, _, err := resolveSpec(inv, sel, Rows{}, engine.ContentAll, withOthers)
		require.NoError(t, err)
		var names []string
		for _, trigger := range spec.Triggers {
			names = append(names, trigger.Name)
		}
		return names
	}
	// A trigger on a view (INSTEAD OF) follows the view, as one on a table
	// follows the table.
	require.Equal(t, []string{"trg_items", "trg_log", "trg_totals"}, triggers(nil))
	require.Equal(t, []string{"trg_totals"}, triggers(Objects{Tables: []string{"orders"}, Views: IncludeYes}))
	require.Empty(t, triggers(Objects{Tables: []string{"orders"}}))
	require.Equal(t, []string{"trg_items", "trg_log"}, triggers(Objects{Exclude: []string{"order_totals"}}))
}

func TestResolveSpec_ExcludeOnlyIsNotScoped(t *testing.T) {
	t.Parallel()
	spec, _, err := resolve(Objects{Exclude: []string{"log_access"}}, Rows{}, engine.ContentAll)
	require.NoError(t, err)
	require.Len(t, spec.Routines, 1)
	require.Len(t, spec.Events, 1)
	require.Len(t, spec.Triggers, 1, "the excluded table's trigger stays behind")
}

func TestResolveSpec_SelectionErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		sel  Objects
		want string
		is   error
	}{
		{"unknown name", Objects{Tables: []string{"orders", "nope"}}, `no table or view named "nope"`, ErrNoSuchObject},
		{"glob matching nothing", Objects{Tables: []string{"zz*"}}, "pattern zz* matches nothing", ErrNoSuchObject},
		{"bad regex", Objects{Tables: []string{"/(/"}}, "pattern /(/", ErrInvalidRequest},
		{"bad glob", Objects{Exclude: []string{"[a"}}, "pattern [a", ErrInvalidRequest},
		{"empty", Objects{Tables: []string{""}}, "empty table pattern", ErrInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := resolve(tt.sel, Rows{}, engine.ContentAll)
			require.ErrorContains(t, err, tt.want)
			require.ErrorIs(t, err, tt.is)
		})
	}
}

func TestResolveSpec_RowsOnlyTakeNoDefinitions(t *testing.T) {
	t.Parallel()
	spec, _, err := resolve(nil, Rows{}, engine.ContentDataReplace)
	require.NoError(t, err)
	require.Len(t, spec.Tables, 5)
	require.Empty(t, spec.Views)
	require.Empty(t, spec.Routines)
	require.Empty(t, spec.Events)
	require.Empty(t, spec.Triggers)

	// Asking for them anyway is refused, not ignored.
	_, _, err = resolve(Objects{Views: IncludeYes}, Rows{}, engine.ContentDataAppend)
	require.ErrorIs(t, err, ErrInvalidRequest)
}

func filterOf(t *testing.T, spec engine.Spec, table string) engine.RowFilter {
	t.Helper()
	for _, work := range spec.Tables {
		if work.Table.Name == table {
			return work.Filter
		}
	}
	t.Fatalf("table %s is not selected", table)
	return engine.RowFilter{}
}

func TestResolveSpec_TimeWindow(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	spec, notices, err := resolve(nil, Rows{
		Since:       since,
		TimeColumn:  "created_at",
		TimeColumns: map[string]string{"orders": "placed_at", "log_access": "at"},
	}, engine.ContentAll)
	require.NoError(t, err)

	require.Equal(t, engine.RowFilter{TimeColumn: "created_at", Since: since}, filterOf(t, spec, "customers"))
	require.Equal(t, engine.RowFilter{TimeColumn: "placed_at", Since: since}, filterOf(t, spec, "orders"))
	require.Equal(t, engine.RowFilter{TimeColumn: "at", Since: since}, filterOf(t, spec, "log_access"))
	// No time column: taken whole, and said so.
	require.True(t, filterOf(t, spec, "order_items").IsZero())
	require.Equal(t, []string{
		"no time column, so every row is taken from: log_error, order_items",
		"rows are filtered, so foreign keys may point at rows that were not taken, in: customers, log_access, orders",
	}, noticeTexts(notices))
	require.Equal(t, NoticeNoTimeColumn, notices[0].Code)
	require.Equal(t, "log_error, order_items", notices[0].Subject)
	require.Equal(t, NoticeRowsFiltered, notices[1].Code)
}

func TestResolveSpec_LimitAndWhere(t *testing.T) {
	t.Parallel()
	spec, notices, err := resolve(Objects{Tables: []string{"orders", "log_error", "customers"}}, Rows{
		Limit:      10,
		TimeColumn: "created_at",
		Where:      map[string]string{"orders": "status = 'open'"},
	}, engine.ContentAll)
	require.NoError(t, err)

	// The time column orders the rows kept even with no window.
	require.Equal(t, engine.RowFilter{Where: "status = 'open'", TimeColumn: "created_at", Limit: 10}, filterOf(t, spec, "orders"))
	require.Equal(t, engine.RowFilter{TimeColumn: "created_at", Limit: 10}, filterOf(t, spec, "customers"))
	require.Equal(t, engine.RowFilter{Limit: 10}, filterOf(t, spec, "log_error"))
	require.Contains(t, noticeTexts(notices), "no primary key or time column, so which rows the limit keeps is arbitrary for: log_error")
}

// What is given for a table replaces what is given for all, and may take
// all of it back.
func TestResolveSpec_RowsOfParticularTables(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	own := Window{Since: since.AddDate(0, -1, 0), Until: since}
	spec, notices, err := resolve(nil, Rows{
		Limit:       10,
		Limits:      map[string]int{"orders": 5, "order_items": 0, "log_access": 0},
		Since:       since,
		Windows:     map[string]Window{"orders": own, "log_access": {}},
		TimeColumn:  "created_at",
		TimeColumns: map[string]string{"orders": "placed_at", "log_access": "at"},
	}, engine.ContentAll)
	require.NoError(t, err)
	require.Equal(t, engine.RowFilter{TimeColumn: "created_at", Since: since, Limit: 10}, filterOf(t, spec, "customers"))
	require.Equal(t, engine.RowFilter{TimeColumn: "placed_at", Since: own.Since, Until: own.Until, Limit: 5}, filterOf(t, spec, "orders"))
	require.True(t, filterOf(t, spec, "order_items").IsZero())
	require.True(t, filterOf(t, spec, "log_access").IsZero())
	require.Contains(t, noticeTexts(notices), "no time column, so every row is taken from: log_error, order_items")

	// They are enough by themselves.
	spec, notices, err = resolve(nil, Rows{Limits: map[string]int{"orders": 5}}, engine.ContentAll)
	require.NoError(t, err)
	require.Equal(t, engine.RowFilter{Limit: 5}, filterOf(t, spec, "orders"))
	require.True(t, filterOf(t, spec, "customers").IsZero())
	require.Len(t, notices, 1)
	require.Equal(t, "orders", notices[0].Subject)
}

func TestResolveSpec_TimeColumnAloneFiltersNothing(t *testing.T) {
	t.Parallel()
	spec, notices, err := resolve(nil, Rows{TimeColumn: "created_at"}, engine.ContentAll)
	require.NoError(t, err)
	require.Empty(t, notices)
	for _, work := range spec.Tables {
		require.True(t, work.Filter.IsZero(), work.Table.Name)
	}
}

func TestResolveSpec_RowErrors(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		sel     Selection
		rows    Rows
		content engine.Content
		want    string
	}{
		{"window without a column", nil, Rows{Since: since}, engine.ContentAll, "a time window needs a time column"},
		{"until before since", nil, Rows{Since: since, Until: since.Add(-time.Hour), TimeColumn: "created_at"}, engine.ContentAll, "is not after since"},
		{"negative limit", nil, Rows{Limit: -1}, engine.ContentAll, "limit must not be negative"},
		{"where for an unselected table", Objects{Tables: []string{"orders"}}, Rows{Where: map[string]string{"customers": "1"}}, engine.ContentAll,
			`a condition is given for "customers", which is not a selected table`},
		{"time column for an unknown table", nil, Rows{TimeColumns: map[string]string{"nope": "x"}}, engine.ContentAll, `a time column is given for "nope"`},
		{"named time column missing", nil, Rows{Since: since, TimeColumns: map[string]string{"orders": "nope"}}, engine.ContentAll,
			`table orders has no column "nope"`},
		{"negative limit of a table", nil, Rows{Limits: map[string]int{"orders": -1}}, engine.ContentAll, "limit of orders must not be negative"},
		{"limit for an unselected table", Objects{Tables: []string{"orders"}}, Rows{Limits: map[string]int{"customers": 1}}, engine.ContentAll,
			`a row limit is given for "customers", which is not a selected table`},
		{"window for an unselected table", Objects{Tables: []string{"orders"}}, Rows{Windows: map[string]Window{"customers": {Since: since}}}, engine.ContentAll,
			`a time window is given for "customers", which is not a selected table`},
		{"window of a table without a column", nil, Rows{Windows: map[string]Window{"orders": {Since: since}}}, engine.ContentAll,
			"a time window is given for table orders, which has no time column"},
		{"window of a table backwards", nil, Rows{TimeColumn: "created_at", Windows: map[string]Window{"orders": {Since: since, Until: since}}}, engine.ContentAll,
			"table orders: "},
		{"limit of a table without rows", nil, Rows{Limits: map[string]int{"orders": 5}}, engine.ContentStructure, "row filters apply to rows"},
		{"filters without rows", nil, Rows{Limit: 5}, engine.ContentStructure, "row filters apply to rows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := resolve(tt.sel, tt.rows, tt.content)
			require.ErrorContains(t, err, tt.want)
			require.ErrorIs(t, err, ErrInvalidRequest)
		})
	}
}

func TestResolveSpec_TablesInOtherSchemas(t *testing.T) {
	t.Parallel()
	inv := &engine.Inventory{
		Tables: []engine.Table{
			{Object: engine.Object{Name: "log"}, Columns: []engine.Column{{Name: "at"}}},
			{Object: engine.Object{Schema: "audit", Name: "log"}, Columns: []engine.Column{{Name: "at"}}},
		},
		Triggers: []engine.Trigger{{Object: engine.Object{Schema: "audit", Name: "stamp"}, Table: engine.Object{Schema: "audit", Name: "log"}}},
	}
	// A bare name matches in every schema; a qualified one only its own.
	spec, _, err := resolveSpec(inv, Objects{Tables: []string{"log"}}, Rows{}, engine.ContentAll, withOthers)
	require.NoError(t, err)
	require.Len(t, spec.Tables, 2)
	require.False(t, spec.Others)

	spec, _, err = resolveSpec(inv, Objects{Tables: []string{"audit.log"}},
		Rows{Where: map[string]string{"audit.log": "at > 5"}}, engine.ContentAll, withOthers)
	require.NoError(t, err)
	require.Equal(t, []string{"audit.log"}, tableNames(spec))
	require.Equal(t, "at > 5", spec.Tables[0].Filter.Where)
	require.Len(t, spec.Triggers, 1)

	// The same condition under the bare name is not that table's.
	_, _, err = resolveSpec(inv, Objects{Tables: []string{"audit.log"}},
		Rows{Where: map[string]string{"log": "at > 5"}}, engine.ContentAll, withOthers)
	require.ErrorContains(t, err, "not a selected table")

	spec, _, err = resolveSpec(inv, nil, Rows{}, engine.ContentAll, withOthers)
	require.NoError(t, err)
	require.True(t, spec.Others, "the whole database takes what is neither table nor view")
}

func TestResolveSpec_Only(t *testing.T) {
	t.Parallel()
	inv := testInventory()

	spec, _, err := resolve(Only{Kinds: []ObjectKind{KindRoutines}}, Rows{}, engine.ContentAll)
	require.NoError(t, err)
	require.Empty(t, spec.Tables)
	require.Empty(t, spec.Views)
	require.Empty(t, spec.Triggers)
	require.Equal(t, inv.Routines, spec.Routines)
	require.True(t, spec.Others)

	spec, _, err = resolve(Only{Kinds: []ObjectKind{KindViews, KindTriggers}, Exclude: []string{"top_*", "log_access"}}, Rows{}, engine.ContentStructure)
	require.NoError(t, err)
	require.Empty(t, spec.Tables)
	require.Equal(t, []string{"order_totals"}, viewNames(spec))
	require.Equal(t, inv.Triggers[:1], spec.Triggers)
	require.Empty(t, spec.Routines)

	for name, tc := range map[string]struct {
		sel     Only
		rows    Rows
		content engine.Content
		want    string
	}{
		"unknown kind": {Only{Kinds: []ObjectKind{"tables"}}, Rows{}, engine.ContentAll, `unknown kind "tables"`},
		"no kind":      {Only{}, Rows{}, engine.ContentAll, "names no kind"},
		"rows only":    {Only{Kinds: []ObjectKind{KindViews}}, Rows{}, engine.ContentDataReplace, "only rows move"},
		"with rows":    {Only{Kinds: []ObjectKind{KindViews}}, Rows{Limit: 5}, engine.ContentAll, "row filters apply to tables"},
	} {
		_, _, err := resolve(tc.sel, tc.rows, tc.content)
		require.ErrorContains(t, err, tc.want, name)
		require.ErrorIs(t, err, ErrInvalidRequest, name)
	}

	_, _, err = resolveSpec(&engine.Inventory{}, Only{Kinds: []ObjectKind{KindEvents}}, Rows{}, engine.ContentAll, withOthers)
	require.ErrorIs(t, err, ErrNoSuchObject)
}

// A trigger goes with its own table, not with one of the same name in
// another schema.
func TestResolveSpec_TriggersByTheirTablesSchema(t *testing.T) {
	t.Parallel()
	object := func(schema, name string) engine.Object { return engine.Object{Schema: schema, Name: name} }
	inv := &engine.Inventory{
		Tables: []engine.Table{{Object: object("", "log")}, {Object: object("audit", "log")}},
		Triggers: []engine.Trigger{
			{Object: object("", "one"), Table: object("", "log")}, {Object: object("audit", "two"), Table: object("audit", "log")},
		},
	}
	for name, tc := range map[string]struct {
		sel  Selection
		want string
	}{
		"the table named":           {Objects{Tables: []string{"audit.log"}}, "two"},
		"the table left out":        {Objects{Exclude: []string{"audit.log"}}, "one"},
		"triggers, a table's not":   {Only{Kinds: []ObjectKind{KindTriggers}, Exclude: []string{"audit.log"}}, "one"},
		"a recovery backup's table": {exactly{tables: map[engine.Object]bool{object("audit", "log"): true}}, "two"},
	} {
		spec, _, err := resolveSpec(inv, tc.sel, Rows{}, engine.ContentAll, withOthers)
		require.NoError(t, err, name)
		require.Len(t, spec.Triggers, 1, name)
		require.Equal(t, tc.want, spec.Triggers[0].Name, name)
	}
}

func TestLosses(t *testing.T) {
	t.Parallel()
	inv := testInventory()
	some, _, err := resolveSpec(inv, Objects{Tables: []string{"orders"}, Views: IncludeYes}, Rows{}, engine.ContentAll, withOthers)
	require.NoError(t, err)
	whole, _, err := resolveSpec(inv, nil, Rows{}, engine.ContentAll, withOthers)
	require.NoError(t, err)
	lose := func(spec engine.Spec, inv *engine.Inventory) exactly { return losses(spec, inv, withOthers) }

	require.True(t, lose(whole, &engine.Inventory{}).empty())
	other := &engine.Inventory{Tables: []engine.Table{{Object: engine.Object{Schema: "crm", Name: "orders"}}}}
	require.True(t, lose(some, other).empty(), "a table of the same name in another schema is not replaced")

	lost := lose(some, inv)
	require.Equal(t, map[engine.Object]bool{{Name: "orders"}: true}, lost.tables)
	require.Len(t, lost.views, 2)
	require.False(t, lost.routines)
	require.False(t, lost.events)

	// Types go with the tables that use them, and no inventory lists them.
	tablesOnly := &engine.Inventory{Tables: inv.Tables[:1]}
	require.True(t, lose(whole, tablesOnly).routines)
	require.False(t, lose(some, tablesOnly).routines)

	// A view may take the place of a table, a table that of a view, and a
	// name may differ in case.
	swapped := &engine.Inventory{
		Tables: []engine.Table{{Object: object("order_totals")}, {Object: object("kept")}},
		Views:  []engine.Object{object("Orders"), object("other")},
	}
	lost = lose(some, swapped)
	require.Equal(t, map[engine.Object]bool{object("order_totals"): true}, lost.tables)
	require.Equal(t, map[engine.Object]bool{object("Orders"): true}, lost.views)

	// A partition goes with its table, also one the source does not have.
	partitioned := &engine.Inventory{Tables: []engine.Table{
		{Object: object("orders")}, {Object: object("orders_2023"), Parents: []engine.Object{object("orders")}},
		{Object: object("log_2023"), Parents: []engine.Object{object("log")}},
	}}
	require.Equal(t, map[engine.Object]bool{object("orders"): true, object("orders_2023"): true}, lose(some, partitioned).tables)

	// A trigger replaces the one of its name, on whichever table that is,
	// unless its name is its table's own.
	triggers, _, err := resolveSpec(inv, Only{Kinds: []ObjectKind{KindTriggers}}, Rows{}, engine.ContentAll, engine.Caps{})
	require.NoError(t, err)
	there := &engine.Inventory{
		Tables:   []engine.Table{{Object: object("a")}},
		Triggers: []engine.Trigger{{Object: object("trg_log"), Table: object("a")}, {Object: object("mine"), Table: object("a")}},
	}
	lost = losses(triggers, there, engine.Caps{})
	require.Equal(t, map[engine.Trigger]bool{there.Triggers[0]: true}, lost.triggers)
	require.Empty(t, lost.tables)
	var spec engine.Spec
	resolveExactly(&spec, there, lost, engine.Caps{})
	require.Equal(t, there.Triggers[:1], spec.Triggers)
	require.True(t, losses(triggers, there, engine.Caps{TriggersOfTables: true}).empty())
}

func TestResolveSpec_ExcludesNothing(t *testing.T) {
	t.Parallel()
	for _, sel := range []Selection{
		Objects{Views: IncludeNo, Exclude: []string{"log_*", "top_customers", "ordrs"}},
		Only{Kinds: []ObjectKind{KindTriggers}, Exclude: []string{"log_access", "ordrs"}},
	} {
		_, notices, err := resolve(sel, Rows{}, engine.ContentAll)
		require.NoError(t, err)
		require.Len(t, notices, 1)
		require.Equal(t, NoticeExcludesNothing, notices[0].Code)
		require.Equal(t, "ordrs", notices[0].Subject)
	}
}

func TestRequireWhole(t *testing.T) {
	t.Parallel()
	ev, part := engine.Table{Object: object("ev")}, engine.Table{Object: object("ev_1")}
	attached := part
	attached.Parents = []engine.Object{ev.Object}
	d := &destination{inventory: &engine.Inventory{Tables: []engine.Table{ev, attached}}}
	move := func(content engine.Content, held ...engine.Table) error {
		spec := engine.Spec{Content: content, Tables: []engine.TableWork{{Table: ev}}}
		return d.requireWhole(spec, &engine.Inventory{Tables: append(held, ev)})
	}
	require.ErrorContains(t, move(engine.ContentAll, attached), "or move only rows")
	require.NoError(t, move(engine.ContentDataReplace, attached), "it is emptied without it")
	// Nothing at the source says that it is part of the table there.
	for _, content := range []engine.Content{engine.ContentAll, engine.ContentDataReplace} {
		err := move(content, part)
		require.ErrorIs(t, err, ErrPartLeftOut)
		require.NotContains(t, err.Error(), "only rows")
	}
	require.NoError(t, move(engine.ContentAll), "one that only the destination has is replaced with it")

	require.ErrorIs(t, d.requireHeld([]engine.Object{ev.Object}), ErrPartLeftOut)
	require.NoError(t, d.requireHeld([]engine.Object{ev.Object, part.Object}))
	require.NoError(t, d.requireHeld([]engine.Object{part.Object}))
}

func TestResolveSpec_PartitionsComeWithTheirTable(t *testing.T) {
	t.Parallel()
	columns := []engine.Column{{Name: "at"}}
	inv := &engine.Inventory{Tables: []engine.Table{
		{Object: object("ev"), Columns: columns},
		{Object: object("ev_1"), Columns: columns, Parents: []engine.Object{object("ev")}},
		{Object: object("ev_1a"), Columns: columns, Parents: []engine.Object{object("ev_1"), object("ev")}},
		{Object: object("ev_2"), Columns: columns, Parents: []engine.Object{object("ev")}},
		{Object: object("x"), Columns: columns},
	}}
	filters := func(sel Selection, rows Rows) map[string]engine.RowFilter {
		spec, _, err := resolveSpec(inv, sel, rows, engine.ContentAll, engine.Caps{})
		require.NoError(t, err)
		filters := map[string]engine.RowFilter{}
		for _, work := range spec.Tables {
			filters[work.Table.String()] = work.Filter
		}
		return filters
	}
	none := engine.RowFilter{}
	require.Equal(t, map[string]engine.RowFilter{"ev": none, "ev_1": none, "ev_1a": none, "ev_2": none},
		filters(Objects{Tables: []string{"ev"}}, Rows{}))
	require.Equal(t, map[string]engine.RowFilter{"ev": none, "ev_1": none, "ev_1a": none},
		filters(Objects{Tables: []string{"ev"}, Exclude: []string{"ev_2"}}, Rows{}))
	require.Equal(t, map[string]engine.RowFilter{"ev_1": none, "ev_1a": none}, filters(Objects{Tables: []string{"ev_1"}}, Rows{}))
	// They stay out with it too, unless they are chosen themselves.
	require.Equal(t, map[string]engine.RowFilter{"x": none}, filters(Objects{Exclude: []string{"ev"}}, Rows{}))
	require.Equal(t, map[string]engine.RowFilter{"ev": none, "ev_2": none},
		filters(Objects{Tables: []string{"ev"}, Exclude: []string{"ev_1"}}, Rows{}))
	require.Equal(t, map[string]engine.RowFilter{"ev_1": none, "ev_1a": none},
		filters(Objects{Tables: []string{"ev_1*"}, Exclude: []string{"ev"}}, Rows{}))

	// What is said of a table is said of its rows, wherever they are.
	paid, few := engine.RowFilter{Where: "paid"}, engine.RowFilter{Where: "few", Limit: 3}
	require.Equal(t, map[string]engine.RowFilter{"ev": paid, "ev_1": few, "ev_1a": few, "ev_2": paid, "x": none},
		filters(nil, Rows{Where: map[string]string{"ev": "paid", "ev_1": "few"}, Limits: map[string]int{"ev_1": 3}}))
}

func TestResolveSpec_Unseen(t *testing.T) {
	t.Parallel()
	inv := &engine.Inventory{
		Tables: []engine.Table{{Object: engine.Object{Name: "orders"}}},
		Unseen: []engine.Unseen{{Kind: engine.CoverRoutines, Grant: "GRANT A"}, {Kind: engine.CoverEvents, Grant: "GRANT B"}},
	}
	kinds := func(sel Selection, content engine.Content) []string {
		_, notices, err := resolveSpec(inv, sel, Rows{}, content, engine.Caps{})
		require.NoError(t, err)
		var kinds []string
		for _, notice := range notices {
			require.Equal(t, NoticeUnseen, notice.Code)
			kinds = append(kinds, notice.Subject)
		}
		return kinds
	}
	require.Equal(t, []string{"routines", "events"}, kinds(nil, engine.ContentAll))
	require.Equal(t, []string{"events"}, kinds(Objects{Routines: IncludeNo}, engine.ContentAll))
	// Nothing is said of what was not asked for.
	require.Empty(t, kinds(Objects{Tables: []string{"orders"}}, engine.ContentAll))
	require.Empty(t, kinds(nil, engine.ContentDataReplace))

	_, _, err := resolveSpec(inv, Only{Kinds: []ObjectKind{KindRoutines}}, Rows{}, engine.ContentAll, engine.Caps{})
	require.ErrorIs(t, err, ErrNoSuchObject)
	require.ErrorContains(t, err, "GRANT A")
	require.NotContains(t, err.Error(), "GRANT B")
}
