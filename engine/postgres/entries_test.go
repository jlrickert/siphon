package postgres

import (
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func TestReadEntries(t *testing.T) {
	t.Parallel()
	const head = "\\restrict x\n\nSET a = 1;\n"
	const first = "--\n-- Name: f(text); Type: FUNCTION; Schema: public; Owner: -\n--\n\n" +
		"CREATE FUNCTION public.f(\"a;\"\"b\" text DEFAULT E'\\';') RETURNS text LANGUAGE sql AS $_$\n--\n-- Name: x; Type: TABLE; Schema: public; Owner: -\n--\nSELECT $1;\n$_$; -- and more;\n\n"
	const second = "--\n-- Name: a; Type: TABLE; b; Type: VIEW; Schema: public; Owner: -\n--\n\n" +
		"SET b = 2;\n\nCREATE VIEW public.\"a; Type: TABLE; b\" AS SELECT 'it''s; ' /* ; /* ; */ ; */;\n"
	const foot = "--\n-- PostgreSQL database dump complete\n--\n\n\\unrestrict x\n"
	entries := readEntries(head + first + second + foot)
	require.Len(t, entries, 4)
	var types []string
	text := ""
	for _, e := range entries {
		types = append(types, e.typ)
		for _, s := range e.statements {
			text += s.text
		}
	}
	require.Equal(t, []string{"", "FUNCTION", "VIEW", ""}, types)
	require.Equal(t, head+first+second+foot, text, "nothing is lost")
	require.Len(t, entries[2].statements, 2)

	// What is not finished, or not a dump, is read to its end.
	for _, odd := range []string{"", ";", "'", `"`, "$$", "$a$ $b$", "/*", "E'\\", "--", "a.", `"a".`, "\\", "--\n-- Name: ", "'x'::"} {
		text = ""
		for _, e := range readEntries(odd) {
			for _, s := range e.statements {
				text += s.text
				s.mentions()
				s.anyMentions()
				s.setsSequence()
				s.after("a")
			}
		}
		require.Equal(t, odd, text)
	}
}

func TestStatement_Mentions(t *testing.T) {
	t.Parallel()
	read := func(sql string) statement { return readEntries(sql)[0].statements[0] }
	public := func(names ...string) []engine.Object {
		var out []engine.Object
		for _, name := range names {
			out = append(out, object("public", name))
		}
		return out
	}
	require.Equal(t, public("v", "a", `B "c"`), read(`CREATE VIEW public.v AS SELECT x, 'public.no' FROM (public.a JOIN public."B ""c""" ON true);`).mentions())
	require.Equal(t, public("t", "s"), read(`ALTER TABLE ONLY public.t ALTER COLUMN id SET DEFAULT nextval('public.s'::regclass);`).mentions())
	require.Equal(t, public("f"), read("CREATE FUNCTION public.f() RETURNS void LANGUAGE sql AS $$SELECT * FROM public.t$$;").mentions())

	require.Equal(t, "k", read(`ALTER TABLE IF EXISTS ONLY public.t DROP CONSTRAINT IF EXISTS "k";`).after("CONSTRAINT"))
	require.Empty(t, read(`DROP TABLE public.t;`).after("CONSTRAINT"))

	value, called, ok := read(`SELECT pg_catalog.setval('"public"."s"', -41, 't');`).setsSequence()
	require.True(t, ok)
	require.Equal(t, []string{"-41", "t"}, []string{value, called})
	value, called, ok = read(`SELECT pg_catalog.setval('"public"."s"', 41, 'f');`).setsSequence()
	require.True(t, ok)
	require.Equal(t, []string{"41", "f"}, []string{value, called})
	_, _, ok = read(`SELECT pg_catalog.setval('"public"."s"', (SELECT 1), 'f');`).setsSequence()
	require.False(t, ok)
}
