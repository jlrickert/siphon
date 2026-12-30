package postgres

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

var (
	toCustomers = OutsideKey{Name: "orders_customer_id_fkey", Table: engine.Object{Name: "orders"}, To: engine.Object{Name: "customers"}}
	oddKey      = OutsideKey{Name: `odd "key"`, Table: engine.Object{Schema: "audit", Name: "Log. Entries"}, To: engine.Object{Name: "customers"}}
)

// guardedBy is the rewrite a plan would name for id with keys, run over in.
func guardedBy(t *testing.T, id engine.RewriteID, in string, keys ...OutsideKey) string {
	t.Helper()
	id, err := guarding(id, keys)
	require.NoError(t, err)
	rewrite, err := Planner{}.Rewrite(id)
	require.NoError(t, err)
	out := rewritten(t, rewrite, in)
	// However the rewrite before it writes, the statements are found.
	bytewise := &keyGuard{keys: keys}
	var again bytes.Buffer
	bytewise.w = &again
	inner, err := Planner{}.Rewrite(engine.RewriteID(strings.Split(string(id), outsideMark)[0]))
	require.NoError(t, err)
	require.NoError(t, inner(iotest.OneByteReader(strings.NewReader(in)), writerFunc(func(p []byte) (int, error) {
		for i := range p {
			if _, err := bytewise.Write(p[i : i+1]); err != nil {
				return i, err
			}
		}
		return len(p), nil
	})))
	require.NoError(t, bytewise.flush())
	require.Equal(t, out, again.String())
	return out
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestGuardKeys(t *testing.T) {
	t.Parallel()
	const key = "ALTER TABLE ONLY public.orders\n" +
		"    ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id)"
	out := guardedBy(t, RewriteFixHeader, dumped, toCustomers)
	require.Contains(t, out, "DO $siphon$\nBEGIN\n"+key+";\nEXCEPTION\n  WHEN undefined_table OR ")
	require.Contains(t, out, "  WHEN foreign_key_violation THEN\nBEGIN\n"+key+" NOT VALID;\nEXCEPTION\n  WHEN wrong_object_type THEN NULL;\nEND;\nEND\n$siphon$;\n")
	// The other key, and everything else, is as it was.
	before, rest, ok := strings.Cut(out, "DO $siphon$\n")
	require.True(t, ok)
	_, after, ok := strings.Cut(rest, "\n$siphon$;\n")
	require.True(t, ok)
	require.Equal(t, rewritten(t, fixHeader, dumped), before+key+";\n"+after)

	// With rows filtered every key is unchecked already.
	out = guardedBy(t, RewriteUncheckKeys, dumped, toCustomers)
	require.Contains(t, out, key+" NOT VALID;\nEXCEPTION\n  WHEN undefined_table OR ")
	require.NotContains(t, out, "foreign_key_violation")
	require.NotContains(t, out, "NOT VALID NOT VALID")
}

func TestGuardKeys_NamesAndComments(t *testing.T) {
	t.Parallel()
	const statements = `ALTER TABLE ONLY public.orders
    ADD CONSTRAINT orders_pkey PRIMARY KEY (id);
ALTER TABLE audit."Log. Entries"
    ADD CONSTRAINT "odd ""key""" FOREIGN KEY ("$siphon$") REFERENCES public.customers(id);
COMMENT ON CONSTRAINT "odd ""key""" ON audit."Log. Entries" IS 'whose;
it''s; is
this';
COMMENT ON CONSTRAINT orders_pkey ON public.orders IS 'kept';
`
	out := guardedBy(t, RewriteFixHeader, statements, oddKey, toCustomers)
	require.True(t, strings.HasPrefix(out, "ALTER TABLE ONLY public.orders\n    ADD CONSTRAINT orders_pkey PRIMARY KEY (id);\nDO $siphonx$\nBEGIN\n"), out)
	require.Contains(t, out, "\n$siphonx$;\nDO $siphon$\nBEGIN\nCOMMENT ON CONSTRAINT")
	require.Contains(t, out, "'whose;\nit''s; is\nthis';\nEXCEPTION\n  WHEN undefined_object THEN NULL;\nEND\n$siphon$;\n")
	require.True(t, strings.HasSuffix(out, "$siphon$;\nCOMMENT ON CONSTRAINT orders_pkey ON public.orders IS 'kept';\n"), out)
}

func TestGuardKeys_LeavesRowsAndLooseEnds(t *testing.T) {
	t.Parallel()
	key := "ALTER TABLE ONLY public.orders\n    ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (c) REFERENCES public.customers(id);\n"
	rows := "COPY public.notes (body) FROM stdin;\n" + key + "\\.\n"
	out := guardedBy(t, RewriteFixHeader, rows+key, toCustomers)
	require.True(t, strings.HasPrefix(out, rows+"DO $siphon$\n"), "a row that reads like the statement is a row")

	for _, in := range []string{
		"", "\n", "no newline", "ALTER TABLE ONLY public.orders", "ALTER TABLE ONLY public.orders\n",
		"ALTER TABLE ONLY public.orders\nALTER TABLE ONLY public.orders\n    ALTER COLUMN x SET STATISTICS 5;\n",
		"ALTER TABLE ONLY public.orders\n    ADD CONSTRAINT another FOREIGN KEY (c) REFERENCES public.customers(id);\n",
		"ALTER TABLE ONLY audit.orders\n    ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (c) REFERENCES public.customers(id);\n",
		"COMMENT ON CONSTRAINT orders_customer_id_fkey ON public.orders IS 'never ends\n",
		"ALTER TABLE ONLY \"unclosed\n", "ALTER TABLE orders\n", "COMMENT ON CONSTRAINT x\n", "COMMENT ON CONSTRAINT x ON y IS 'z';\n",
	} {
		require.Equal(t, in, guardedBy(t, RewriteFixHeader, in, toCustomers))
	}
}

func TestGuardKeys_Errors(t *testing.T) {
	t.Parallel()
	_, err := Planner{}.Rewrite(RewriteFixHeader + outsideMark + "{")
	require.ErrorContains(t, err, "foreign keys")
	_, err = Planner{}.Rewrite("nothing" + outsideMark + "[]")
	require.Error(t, err)

	id, err := guarding(RewriteFixHeader, []OutsideKey{toCustomers})
	require.NoError(t, err)
	rewrite, err := Planner{}.Rewrite(id)
	require.NoError(t, err)
	require.ErrorIs(t, rewrite(strings.NewReader(dumped), writerFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe })), io.ErrClosedPipe)
}

func TestPlan_KeysToTablesLeftOut(t *testing.T) {
	t.Parallel()
	facts := Facts{Outside: []OutsideKey{toCustomers, oddKey}}
	spec := engine.Spec{Tables: []engine.TableWork{{Table: orders}, {Table: auditLog}}}
	want, err := guarding(RewriteFixHeader, facts.Outside)
	require.NoError(t, err)

	p := dumpPlan(t, spec, facts)
	require.Equal(t, want, p.Steps[len(p.Steps)-1].Rewrite)
	require.Equal(t, []string{NoticeKeysOutside}, codes(p.Notices))
	require.Equal(t, "customers", p.Notices[0].Subject)
	require.Contains(t, p.Notices[0].Text, "orders to customers, audit.Log. Entries to customers")
	for _, step := range p.Steps[:len(p.Steps)-1] {
		require.NotContains(t, string(step.Rewrite), outsideMark, "only the step that adds keys")
	}

	spec.Read = engine.Snapshot{}
	p = dumpPlan(t, spec, facts)
	require.Equal(t, want, p.Steps[0].Rewrite)
	require.Equal(t, []string{NoticeKeysOutside}, codes(p.Notices))

	spec.Read = nil
	spec.Tables[0].Filter = engine.RowFilter{Limit: 5}
	p = dumpPlan(t, spec, facts)
	want, err = guarding(RewriteUncheckKeys, facts.Outside)
	require.NoError(t, err)
	require.Equal(t, want, p.Steps[len(p.Steps)-1].Rewrite)
	require.Equal(t, []string{NoticeKeysNotValid, NoticeKeysOutside}, codes(p.Notices))
}
