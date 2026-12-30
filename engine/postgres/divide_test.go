package postgres

import (
	_ "embed"
	"slices"
	"strings"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// The definitions pg_dump writes of testdata/parts.sql. The integration
// tests restore parts of a dump of the same tables for real.
var (
	//go:embed testdata/parts.pre-data.sql
	partsPre string
	//go:embed testdata/parts.post-data.sql
	partsPost string
	//go:embed testdata/parts.clean.sql
	partsClean string
)

const partsSequences = `SELECT pg_catalog.setval('"public"."customers_id_seq"', 20, 't');
SELECT pg_catalog.setval('"public"."orders_id_seq"', 200, 't');
SELECT pg_catalog.setval('"public"."shared_seq"', 220, 't');
`

func table(names ...string) []engine.Object {
	var out []engine.Object
	for _, name := range names {
		schema, name, ok := strings.Cut(name, "/")
		if !ok {
			schema, name = "public", schema
		}
		out = append(out, object(schema, name))
	}
	return out
}

func allViews(engine.Object) bool { return true }

// divideParts divides the recorded definitions: what is removed, made
// before and after the rows, and the sequences' values.
func divideParts(t *testing.T, part engine.Part) (drop, pre, post, sequences string, notices []engine.Notice) {
	t.Helper()
	division, err := planner{}.Divide(part, []engine.Definitions{
		{Phase: PhaseDrop, SQL: []byte(partsClean[:strings.Index(partsClean, "\nCREATE SCHEMA ")+1])},
		{Phase: PhasePreData, SQL: []byte(partsPre)},
		{Phase: PhasePostData, SQL: []byte(partsPost)},
		{Phase: PhaseSequences, SQL: []byte(partsSequences)},
	})
	require.NoError(t, err)
	require.Len(t, division.SQL, 4)
	return string(division.SQL[0]), string(division.SQL[1]), string(division.SQL[2]), string(division.SQL[3]), division.Notices
}

func TestDivide_WithoutATable(t *testing.T) {
	t.Parallel()
	drop, pre, post, sequences, notices := divideParts(t, engine.Part{
		Tables:  table("audit/Odd; Type: TABLE", "ev", "ev_1", "ev_2", "kid", "orders", "par"),
		LeftOut: table("customers"), View: allViews, Routines: true, Triggers: true,
	})
	// Nothing of the table is made or removed. What uses it is tried, in a
	// block of its own, and is all that names it.
	for _, own := range []string{"CREATE TABLE public.customers", "customers_id_seq", "customers_email_key", "customers_secret", "customers_touch",
		"customer_stats", "DROP TABLE IF EXISTS public.customers", "ADD TABLE ONLY public.customers", "a secret; really", "RULE keep"} {
		require.NotContains(t, drop+pre+post+sequences, own)
	}
	for _, sql := range []string{pre, post} {
		for _, e := range readEntries(sql) {
			for _, s := range e.statements {
				if !s.starts("DO") {
					require.NotContains(t, s.mentions(), object("public", "customers"), s.text)
				}
			}
		}
	}
	require.Contains(t, pre, "\nCREATE TABLE public.orders (")
	require.Contains(t, pre, "\nCREATE VIEW public.plain_orders AS")
	require.Contains(t, drop, "DROP TABLE IF EXISTS public.orders;")
	require.NotContains(t, drop, "ev_1_pkey", "it goes with its table")
	require.Contains(t, sequences, "200")
	require.Contains(t, sequences, "DO ", "others may use the shared one, so it only goes forward")
	require.Len(t, notices, 1)
	require.Equal(t, NoticeNeedsLeftOut, notices[0].Code)
}

func TestDivide_SomeTables(t *testing.T) {
	t.Parallel()
	drop, pre, post, sequences, notices := divideParts(t, engine.Part{
		Tables: table("par"), LeftOut: table("audit/Odd; Type: TABLE", "customers", "ev", "ev_1", "ev_2", "kid", "orders"),
		Scoped: true, View: func(engine.Object) bool { return false }, Triggers: true,
	})
	require.Contains(t, drop, "DROP TABLE IF EXISTS public.par;")
	require.Equal(t, 1, strings.Count(drop, "DROP "))
	require.Equal(t, 1, strings.Count(pre, "CREATE "), pre)
	require.NotContains(t, post, "ALTER ")
	require.NotContains(t, post, "CREATE ")
	require.NotContains(t, sequences, "setval")
	require.Empty(t, notices)

	// The types a table's columns have come with it; what else there is
	// does not.
	_, pre, _, _, _ = divideParts(t, engine.Part{
		Tables: table("orders"), LeftOut: table("audit/Odd; Type: TABLE", "customers", "ev", "ev_1", "ev_2", "kid", "par"),
		Scoped: true, View: func(engine.Object) bool { return false }, Triggers: true,
	})
	for _, needed := range []string{"CREATE TYPE public.status", "CREATE DOMAIN public.price", "CREATE SEQUENCE public.shared_seq", "CREATE FUNCTION public.touch"} {
		require.Contains(t, pre, needed)
	}
	for _, not := range []string{"CREATE EXTENSION", "CREATE SCHEMA", "CREATE AGGREGATE", "tidy", "close_all"} {
		require.NotContains(t, pre, not)
	}
}

// A type of entry this does not know is refused when it names a table that
// is left out, and is passed on otherwise.
func TestDivide_Unknown(t *testing.T) {
	t.Parallel()
	divide := func(on string) (*engine.Division, error) {
		sql := "--\n-- Name: o; Type: TABLE; Schema: public; Owner: -\n--\n\nCREATE TABLE public.o (id integer);\n\n" +
			"--\n-- Name: n; Type: NOVELTY; Schema: public; Owner: -\n--\n\nCREATE NOVELTY n ON public." + on + ";\n\n"
		return planner{}.Divide(engine.Part{Tables: table("o"), LeftOut: table("c"), View: allViews, Routines: true, Triggers: true},
			[]engine.Definitions{{Phase: PhasePreData, SQL: []byte(sql)}})
	}
	_, err := divide("c")
	require.ErrorIs(t, err, engine.ErrUnsupported)
	require.ErrorContains(t, err, "NOVELTY")
	division, err := divide("o")
	require.NoError(t, err)
	require.Contains(t, string(division.SQL[0]), "CREATE NOVELTY n ON public.o;")

	_, err = planner{}.Divide(engine.Part{}, []engine.Definitions{{Phase: "something"}})
	require.ErrorIs(t, err, engine.ErrUnsupported)
}

// Every type of entry a dump of the test's tables has is one this knows.
func TestDivide_KnowsItsTypes(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, e := range readEntries(partsPre + partsPost) {
		require.Contains(t, classes, e.typ)
		seen[e.typ] = true
	}
	require.Greater(t, len(seen), 20, "%v", slices.Sorted(func(yield func(string) bool) {
		for typ := range seen {
			if !yield(typ) {
				return
			}
		}
	}))
}
