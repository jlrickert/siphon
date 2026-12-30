package postgres

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const dumped = `--
-- PostgreSQL database dump
--

\restrict abc123

SET statement_timeout = 0;
SET transaction_timeout = 0;
SELECT pg_catalog.set_config('search_path', '', false);

ALTER TABLE IF EXISTS ONLY public.orders DROP CONSTRAINT IF EXISTS orders_customer_id_fkey;
DROP TABLE IF EXISTS public.orders;
--
-- Name: orders; Type: TABLE
--

CREATE TABLE public.orders (
    note text DEFAULT 'SET transaction_timeout = 0;'
);
ALTER TABLE ONLY public.orders
    ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id);
ALTER TABLE ONLY public.orders
    ADD CONSTRAINT checked_fkey FOREIGN KEY (x) REFERENCES public.x(id) NOT VALID;

\unrestrict abc123
`

func rewritten(t *testing.T, rewrite func(io.Reader, io.Writer) error, in string) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, rewrite(strings.NewReader(in), &out))
	return out.String()
}

func TestFixHeader(t *testing.T) {
	t.Parallel()
	fixed := rewritten(t, fixHeader, dumped)
	// Only the setting at the top is rewritten; the rest is untouched.
	require.Equal(t, strings.Replace(dumped, "SET transaction_timeout = 0;", timeoutGuarded, 1), fixed)
	require.Contains(t, fixed, "DEFAULT 'SET transaction_timeout = 0;'")
	// A dump with no header, or none at all, passes as it is.
	require.Equal(t, "COPY x FROM stdin;\n1\n\\.\n", rewritten(t, fixHeader, "COPY x FROM stdin;\n1\n\\.\n"))
	require.Empty(t, rewritten(t, fixHeader, ""))
	require.Equal(t, "no newline", rewritten(t, fixHeader, "no newline"))
}

func TestKeepDrops(t *testing.T) {
	t.Parallel()
	drops := rewritten(t, keepDrops, dumped)
	require.Contains(t, drops, "DROP TABLE IF EXISTS public.orders;")
	require.Contains(t, drops, "\nBEGIN\nALTER TABLE IF EXISTS ONLY public.orders DROP CONSTRAINT IF EXISTS orders_customer_id_fkey;\nEXCEPTION\n  WHEN invalid_table_definition THEN NULL;\nEND\n")
	require.Contains(t, drops, timeoutGuarded)
	require.NotContains(t, drops, "CREATE")
	require.NotContains(t, drops, "ADD CONSTRAINT")
	require.True(t, strings.HasSuffix(drops, "\\unrestrict abc123\n"), "psql is let out of restricted mode")

	// A pg_dump that writes no \restrict gets no \unrestrict.
	plain := strings.NewReplacer("\\restrict abc123\n", "", "\\unrestrict abc123\n", "").Replace(dumped)
	require.NotContains(t, rewritten(t, keepDrops, plain), "unrestrict")
}

// A name may hold newlines, quotes and anything else: the statement goes on
// to its end, and so do the removals after it.
func TestKeepDropsNamesOverLines(t *testing.T) {
	t.Parallel()
	key := "ALTER TABLE IF EXISTS ONLY public.\"x\n\\! id\ny\" DROP CONSTRAINT IF EXISTS \"x\n\"\"\nCREATE\";"
	drops := "DROP TABLE IF EXISTS public.\"x\n\\! id\ny\";\nDROP FUNCTION IF EXISTS public.f(integer);\n"
	in := "\\restrict k\n" + key + "\n" + drops + "CREATE TABLE public.\"x\n\\! id\ny\" (\n);\n"
	require.Equal(t, "\\restrict k\n"+guardRemoval(key)+drops+"\\unrestrict k\n", rewritten(t, keepDrops, in))
}

func TestUncheckKeys(t *testing.T) {
	t.Parallel()
	unchecked := rewritten(t, uncheckKeys, dumped)
	require.Contains(t, unchecked, "REFERENCES public.customers(id) NOT VALID;")
	require.Contains(t, unchecked, "REFERENCES public.x(id) NOT VALID;\n")
	require.NotContains(t, unchecked, "NOT VALID NOT VALID")
	require.Contains(t, unchecked, timeoutGuarded)
	require.Contains(t, unchecked, "DEFAULT 'SET transaction_timeout = 0;'")
}

func TestKeepSearchPath(t *testing.T) {
	t.Parallel()
	rows := "\\restrict k\nSET statement_timeout = 0;\n" + emptySearchPath + "\nCOPY public.x (id) FROM stdin;\n1\n\\.\n" +
		"SELECT pg_catalog.set_config('search_path', '', false);\n"
	kept := rewritten(t, keepSearchPath, rows)
	require.Equal(t, "\\restrict k\nSET statement_timeout = 0;\nCOPY public.x (id) FROM stdin;\n1\n\\.\n"+
		"SELECT pg_catalog.set_config('search_path', '', false);\n", kept, "only the opening setting goes")
	require.Contains(t, rewritten(t, fixHeader, rows), "COPY public.x (id) FROM stdin;\n1")
	require.Equal(t, 2, strings.Count(rewritten(t, fixHeader, rows), emptySearchPath))
}

// pg_dump --clean first replaces a view that needs a primary key with one
// that does not.
func TestRemovals_ViewStandIns(t *testing.T) {
	t.Parallel()
	const placeholder = "CREATE OR REPLACE VIEW public.\"v \"\"x\"\"\nAS\" AS\nSELECT\n    NULL::integer AS id,\n    NULL::text AS \"a;\nb\";\n"
	const view = "DROP VIEW IF EXISTS public.v2;\n"
	const key = "ALTER TABLE IF EXISTS ONLY public.c DROP CONSTRAINT IF EXISTS c_pkey;\n"
	const removals = view + key
	const rest = "CREATE VIEW public.v2 AS\nSELECT 1;\nCREATE OR REPLACE VIEW public.v2 AS\nSELECT 2;\n"
	in := "\\restrict k\n" + placeholder + removals + "SELECT 'something else';\n" + placeholder + rest

	whole := rewritten(t, fixRemovals, in)
	require.Equal(t, 2, strings.Count(whole, "DO '"))
	require.Contains(t, whole, `to_regclass(''"public"."v ""x""`+"\n"+`AS"'')`)
	require.NotContains(t, whole, "NULL::integer")
	require.True(t, strings.HasSuffix(whole, rest), "what the dump makes stays as it is")

	drops := rewritten(t, keepDrops, "\\restrict k\n"+placeholder+removals+rest)
	require.Equal(t, 1, strings.Count(drops, "DO '"))
	require.True(t, strings.HasSuffix(drops, "END\n';\n"+view+guardRemoval(key)+"\\unrestrict k\n"), drops)
}
