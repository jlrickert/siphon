package postgres

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// NoticeNeedsLeftOut: a restore of part of a backup has definitions that use
// a table that is left out.
const NoticeNeedsLeftOut = "needs-left-out"

var _ engine.Divider = planner{}

// Divide takes the definitions of a backup apart by what pg_dump says of
// each entry, and by the names in its statements, which pg_dump writes with
// their schemas:
//
//   - What belongs to a table that is left out goes with it: its indexes,
//     constraints and triggers, and the sequences only it uses.
//   - What uses such a table and is not part of it (a view, a policy, a
//     foreign key) is made where the destination has what it uses, and is
//     missing elsewhere. A notice names those.
//   - What other tables of the destination may use too, such as types and
//     functions, stays as it is where they do.
//
// An entry of a type it does not know that names a table left out is an
// error, as is any backup with content that is not of these steps.
func (planner) Divide(part engine.Part, definitions []engine.Definitions) (*engine.Division, error) {
	d := &division{part: part, relations: map[engine.Object]fate{}, routines: map[engine.Object]fate{}, made: map[engine.Object][]*piece{}, partKeys: map[engine.Object]bool{}}
	for _, table := range part.LeftOut {
		d.relations[table] = fateOut
	}
	pieces := make([][]*piece, len(definitions))
	for i, def := range definitions {
		switch def.Phase {
		case PhaseDrop, PhaseSequences:
		case PhasePreData, PhasePostData:
			for _, e := range readEntries(string(def.SQL)) {
				p := newPiece(e)
				pieces[i] = append(pieces[i], p)
				d.pieces = append(d.pieces, p)
			}
		default:
			return nil, fmt.Errorf("postgresql: its %s cannot be taken apart: %w", def.Phase, engine.ErrUnsupported)
		}
	}
	if err := d.decide(); err != nil {
		return nil, err
	}
	out := &engine.Division{SQL: make([][]byte, len(definitions)), Notices: d.notices()}
	for i, def := range definitions {
		var sql strings.Builder
		switch def.Phase {
		case PhaseDrop:
			d.writeRemovals(&sql, string(def.SQL))
		case PhaseSequences:
			d.writeSequences(&sql, string(def.SQL))
		default:
			for _, p := range pieces[i] {
				d.write(&sql, p)
			}
		}
		out.SQL[i] = []byte(sql.String())
	}
	return out, nil
}

// fate is what becomes of something in the backup.
type fate int

const (
	// fateKept is restored, in place of what the destination has.
	fateKept fate = iota + 1
	// fateNeeded is made where the destination does not have it.
	fateNeeded
	// fateTried uses what is left out, and is made where that can be.
	fateTried
	// fateOut is left out.
	fateOut
)

// class is how an entry stands to the tables of a backup.
type class int

const (
	classUnknown class = iota
	// classFrame is what is around the entries.
	classFrame
	classTable
	classView
	classSequence
	classRoutine
	// classOther makes something else that has a name with a schema.
	classOther
	// classOn is part of the relation it names first, and classBetween of
	// every one it names.
	classOn
	classBetween
	// classAbout says something about what it names first: a comment.
	classAbout
	// classGlobal is of the database as a whole.
	classGlobal
	// classNever is not needed, and holds something of the rows.
	classNever
)

var classes = map[string]class{
	"": classFrame,

	"TABLE": classTable, "FOREIGN TABLE": classTable,
	"VIEW": classView, "MATERIALIZED VIEW": classView,
	"SEQUENCE": classSequence,
	"FUNCTION": classRoutine, "PROCEDURE": classRoutine, "AGGREGATE": classRoutine,

	"TYPE": classOther, "SHELL TYPE": classOther, "DOMAIN": classOther, "COLLATION": classOther, "CONVERSION": classOther,
	"OPERATOR": classOther, "OPERATOR CLASS": classOther, "OPERATOR FAMILY": classOther, "PROPERTY GRAPH": classOther,
	"TEXT SEARCH PARSER": classOther, "TEXT SEARCH DICTIONARY": classOther, "TEXT SEARCH TEMPLATE": classOther,
	"TEXT SEARCH CONFIGURATION": classOther,

	"DEFAULT": classOn, "CONSTRAINT": classOn, "CHECK CONSTRAINT": classOn, "FK CONSTRAINT": classOn, "INDEX": classOn,
	"TRIGGER": classOn, "RULE": classOn, "POLICY": classOn, "ROW SECURITY": classOn, "STATISTICS": classOn,
	"MATERIALIZED VIEW DATA": classOn,

	"TABLE ATTACH": classBetween, "INDEX ATTACH": classBetween, "SEQUENCE OWNED BY": classBetween, "PUBLICATION TABLE": classBetween,

	"COMMENT": classAbout, "ACL": classAbout, "SECURITY LABEL": classAbout,

	"EXTENSION": classGlobal, "SCHEMA": classGlobal, "PUBLICATION": classGlobal, "PUBLICATION TABLES IN SCHEMA": classGlobal,
	"SUBSCRIPTION": classGlobal, "SUBSCRIPTION TABLE": classGlobal, "EVENT TRIGGER": classGlobal, "CAST": classGlobal,
	"TRANSFORM": classGlobal, "PROCEDURAL LANGUAGE": classGlobal, "ACCESS METHOD": classGlobal, "FOREIGN DATA WRAPPER": classGlobal,
	"SERVER": classGlobal, "USER MAPPING": classGlobal, "DEFAULT ACL": classGlobal, "DATABASE": classGlobal,
	"DATABASE PROPERTIES": classGlobal, "BLOB": classGlobal, "BLOBS": classGlobal, "BLOB METADATA": classGlobal,

	"STATISTICS DATA": classNever,
}

// piece is an entry and what becomes of it.
type piece struct {
	entry
	class class
	// makes is what it defines, if that has a name with a schema: a table,
	// an index. on is what it is part of or about.
	makes, on engine.Object
	// aboutRoutine: on is a routine.
	aboutRoutine bool
	names        []engine.Object

	fate fate
	// needed is set beside fateTried too.
	needed bool
}

func newPiece(e entry) *piece {
	p := &piece{entry: e, class: classes[e.typ], fate: fateKept}
	first := statement{}
	for _, s := range e.statements {
		if setting(s) {
			continue
		}
		if len(first.tokens) == 0 {
			first = s
		}
		p.names = append(p.names, s.mentions()...)
	}
	subject := engine.Object{}
	if len(p.names) > 0 {
		subject = p.names[0]
	}
	switch p.class {
	case classTable, classView, classRoutine, classOther:
		p.makes = subject
	case classSequence:
		p.makes = subject
		if first.starts("ALTER") { // an identity column's: ALTER TABLE ... ( SEQUENCE NAME ...
			p.on = subject
			if at := slices.IndexFunc(first.tokens, func(t token) bool { return t.is("SEQUENCE") }); at >= 0 {
				if named := (statement{tokens: first.tokens[at:]}).mentions(); len(named) > 0 {
					p.makes = named[0]
				}
			}
		}
	case classOn:
		p.on = subject
		switch p.typ {
		case "STATISTICS": // CREATE STATISTICS name ON columns FROM table
			p.makes, p.on = subject, engine.Object{}
			if at := slices.IndexFunc(first.tokens, func(t token) bool { return t.is("FROM") }); at >= 0 {
				if from := (statement{tokens: first.tokens[at:]}).mentions(); len(from) > 0 {
					p.on = from[0]
				}
			}
		case "INDEX":
			p.makes = engine.Object{Schema: subject.Schema, Name: first.after("INDEX")}
		case "CONSTRAINT":
			p.makes = engine.Object{Schema: subject.Schema, Name: first.after("CONSTRAINT")}
		}
	case classAbout:
		p.on = subject
		for _, word := range []string{"FUNCTION", "PROCEDURE", "AGGREGATE", "ROUTINE"} {
			p.aboutRoutine = p.aboutRoutine || slices.ContainsFunc(first.tokens[:min(len(first.tokens), 6)], func(t token) bool { return t.is(word) })
		}
	}
	return p
}

// setting reports whether a statement is one of the session's settings,
// which pg_dump writes before the entry they are for, and so after another.
func setting(s statement) bool { return s.starts("SET") }

type division struct {
	part   engine.Part
	pieces []*piece
	// relations and routines are what became of each name that is not
	// simply kept: tables, views, sequences, indexes and types share their
	// names, and routines have theirs.
	relations, routines map[engine.Object]fate
	// made are the entries that make each name.
	made map[engine.Object][]*piece
	// partKeys are the keys and indexes of partitions that are part of
	// their partitioned table's. pg_dump removes such a key by itself, which
	// the server refuses; a backup from before guardRemoval has that.
	partKeys map[engine.Object]bool
}

func (d *division) known(o engine.Object) (fate, bool) {
	r, ok := d.relations[o]
	if f, also := d.routines[o]; also && f > r {
		return f, true
	}
	return r, ok
}

// settle gives a piece its fate, and what it makes.
func (d *division) settle(p *piece, f fate) {
	p.fate = f
	if p.makes == (engine.Object{}) {
		return
	}
	if p.class == classRoutine {
		d.routines[p.makes] = max(d.routines[p.makes], f)
	} else {
		d.relations[p.makes] = max(d.relations[p.makes], f)
	}
}

func (d *division) isOut(o engine.Object) bool { return d.relations[o] == fateOut }

func (d *division) decide() error {
	for _, p := range d.pieces {
		if p.makes != (engine.Object{}) {
			d.made[p.makes] = append(d.made[p.makes], p)
		}
		if p.typ == "INDEX ATTACH" && len(p.names) > 1 { // ALTER INDEX whole ATTACH PARTITION part
			d.partKeys[p.names[1]] = true
		}
	}
	d.leaveOut()
	if err := d.try(); err != nil {
		return err
	}
	d.need()
	return nil
}

// leaveOut settles what is left out, and what is part of it.
func (d *division) leaveOut() {
	for _, p := range d.pieces {
		switch {
		case p.class == classTable && d.isOut(p.makes),
			p.class == classView && !d.part.View(p.makes),
			p.class == classNever,
			p.typ == "TRIGGER" && !d.part.Triggers:
			d.settle(p, fateOut)
		}
	}
	// A sequence is left out with the table it belongs to, unless another
	// that is not takes its values from it.
	used := map[engine.Object]bool{}
	for _, p := range d.pieces {
		if p.class == classTable && p.fate != fateOut || p.typ == "DEFAULT" && !d.isOut(p.on) {
			for _, o := range p.names {
				used[o] = true
			}
		}
	}
	for _, p := range d.pieces {
		if p.typ == "SEQUENCE OWNED BY" && len(p.names) > 1 && d.isOut(p.names[1]) && !used[p.names[0]] {
			d.relations[p.names[0]] = fateOut
		}
	}
	for changed := true; changed; {
		changed = false
		for _, p := range d.pieces {
			if p.fate == fateOut {
				continue
			}
			out := false
			switch p.class {
			case classSequence:
				out = d.isOut(p.makes) || d.isOut(p.on)
			case classOn:
				out = d.isOut(p.on)
			case classBetween:
				out = slices.ContainsFunc(p.names, d.isOut)
			case classAbout:
				out = !p.aboutRoutine && d.isOut(p.on)
			}
			if out {
				d.settle(p, fateOut)
				changed = true
			}
		}
	}
}

// try settles what uses something that is left out, or that itself may not
// come to be.
func (d *division) try() error {
	for changed := true; changed; {
		changed = false
		for _, p := range d.pieces {
			if p.fate != fateKept || p.class == classTable || p.class == classFrame {
				continue
			}
			uses := slices.ContainsFunc(p.names, func(o engine.Object) bool {
				f, _ := d.known(o)
				return f == fateTried || f == fateOut
			})
			if !uses && (p.class != classView || d.relations[p.makes] != fateTried) {
				continue
			}
			if p.class == classUnknown {
				return fmt.Errorf("postgresql: it has a %s, which siphon does not know, that names a table left out: %w", p.typ, engine.ErrUnsupported)
			}
			if p.typ == "RULE" && p.replacesView() {
				d.relations[p.on] = fateTried
			}
			d.settle(p, fateTried)
			changed = true
		}
	}
	// A comment, say, may be on something that has no name to go by and is
	// not made after all, such as a policy.
	for _, p := range d.pieces {
		if p.class == classAbout && p.fate == fateKept {
			p.fate = fateTried
		}
	}
	return nil
}

// replacesView reports whether the piece is a view's own definition, which
// comes after a stand-in for it where the view needs a primary key.
func (p *piece) replacesView() bool {
	return slices.ContainsFunc(p.statements, func(s statement) bool { return s.starts("CREATE", "OR", "REPLACE", "VIEW") })
}

// need settles, where not everything comes, what does not and what is needed.
func (d *division) need() {
	if !d.part.Scoped && d.part.Routines {
		return
	}
	chosen := map[engine.Object]bool{}
	for _, table := range d.part.Tables {
		chosen[table] = true
	}
	wanted := func(p *piece) bool {
		switch p.class {
		case classFrame, classTable, classView:
			return true
		case classRoutine:
			return d.part.Routines
		}
		if !d.part.Scoped {
			return true
		}
		switch p.class {
		case classSequence:
			return p.on != (engine.Object{}) || slices.ContainsFunc(d.pieces, func(o *piece) bool {
				return o.typ == "SEQUENCE OWNED BY" && o.fate != fateOut && len(o.names) > 1 && o.names[0] == p.makes && chosen[o.names[1]]
			})
		case classOn, classBetween:
			return p.typ != "PUBLICATION TABLE"
		case classAbout:
			return !p.aboutRoutine && (chosen[p.on] || slices.ContainsFunc(d.made[p.on], func(o *piece) bool { return o.class == classView }))
		}
		return false
	}
	var waiting, coming []*piece
	for _, p := range d.pieces {
		switch {
		case p.fate == fateOut:
		case wanted(p):
			coming = append(coming, p)
		default:
			waiting = append(waiting, p)
		}
	}
	pending := map[*piece]bool{}
	for _, p := range waiting {
		pending[p] = true
	}
	schemas, extensions := map[string]bool{}, false
	for len(coming) > 0 {
		p := coming[0]
		coming = coming[1:]
		for _, o := range append(slices.Clone(p.names), p.makes) {
			schemas[o.Schema] = true
			// What a table names and no entry makes is an extension's.
			extensions = extensions || p.class == classTable && len(d.made[o]) == 0
			for _, maker := range d.made[o] {
				if pending[maker] {
					delete(pending, maker)
					maker.needed = true
					coming = append(coming, maker)
				}
			}
		}
	}
	for _, p := range waiting {
		if pending[p] && d.part.Scoped {
			p.needed = p.typ == "EXTENSION" && extensions ||
				p.typ == "SCHEMA" && len(p.statements) > 0 && schemas[p.statements[0].after("SCHEMA")]
		}
		switch {
		case !p.needed:
			d.settle(p, fateOut)
		case p.fate == fateKept:
			d.settle(p, fateNeeded)
		}
	}
}

// notices names what uses a table that is left out.
func (d *division) notices() []engine.Notice {
	var uses []string
	for _, p := range d.pieces {
		if p.fate != fateTried || p.class == classAbout || p.class == classOn && d.relations[p.on] == fateTried {
			continue // what is part of a view goes with it
		}
		name := strings.ToLower(p.typ)
		switch {
		case p.makes != (engine.Object{}):
			name += " " + p.makes.String()
		case p.on != (engine.Object{}):
			name = "a " + name + " of " + p.on.String()
		}
		if !slices.Contains(uses, name) {
			uses = append(uses, name)
		}
	}
	if len(uses) == 0 {
		return nil
	}
	slices.Sort(uses)
	list := strings.Join(uses, ", ")
	return []engine.Notice{{Code: NoticeNeedsLeftOut, Subject: list,
		Text: "these use tables that are left out, and are made only where the destination has what they use: " + list}}
}

// What a statement is stopped by when the destination lacks what it uses,
// when it has it already, and when something there still uses it.
const (
	cannotUse   = cannotPointAt + " OR undefined_object OR undefined_function"
	isThere     = "duplicate_object OR duplicate_table OR duplicate_function OR duplicate_schema"
	isStillUsed = "dependent_objects_still_exist"
)

// shared reports whether something the destination has besides what is
// restored may use what the piece makes, so that it is not replaced by
// force: a type, a function, a schema.
func (p *piece) shared() bool {
	switch p.class {
	case classRoutine, classOther:
		return true
	case classSequence:
		return p.on == (engine.Object{})
	case classGlobal:
		return p.typ == "SCHEMA" || p.typ == "EXTENSION"
	}
	return false
}

// write writes what is loaded of a piece.
func (d *division) write(sql *strings.Builder, p *piece) {
	if p.class == classFrame {
		for _, s := range p.statements {
			sql.WriteString(s.text)
		}
		return
	}
	var body, settings strings.Builder
	for _, s := range p.statements {
		if setting(s) {
			settings.WriteString(s.text)
		} else {
			body.WriteString(s.text)
		}
	}
	handlers := ""
	if p.fate == fateTried {
		then := "NULL"
		if p.typ == "RULE" && p.replacesView() {
			// Its stand-in is there, and would pass for the view.
			then = "DROP VIEW IF EXISTS " + qualified(p.on)
		}
		handlers += "  WHEN " + cannotUse + " THEN " + then + ";\n"
	}
	if p.needed || p.shared() {
		handlers += "  WHEN " + isThere + " THEN NULL;\n"
	}
	switch text := body.String(); {
	case p.fate == fateKept && handlers == "":
		sql.WriteString(text)
	case p.fate == fateOut:
	case p.typ == "FK CONSTRAINT" && p.fate == fateTried:
		statement := strings.TrimSpace(text[strings.Index(text, "\nALTER TABLE ")+1:])
		if strings.HasPrefix(statement, "ALTER TABLE ") {
			sql.WriteString("\n" + guardKey(statement) + "\n")
		} else { // guarded when the backup was made
			sql.WriteString(text)
		}
	default:
		sql.WriteString("\n" + attempt(text, handlers) + "\n")
	}
	sql.WriteString(settings.String())
}

// attempt runs statements, all or none, in a block that handles their errors.
// They are run from a string, as a block reads statements by rules of its
// own.
func attempt(statements, handlers string) string {
	tag := "$part$"
	for strings.Contains(statements, tag) {
		tag = strings.TrimSuffix(tag, "$") + "x$"
	}
	return block("EXECUTE "+tag+statements+tag+";", handlers)
}

// writeRemovals writes the statements that remove what is restored, of
// those that remove all the backup holds.
func (d *division) writeRemovals(sql *strings.Builder, text string) {
	for _, e := range readEntries(text) {
		for _, s := range e.statements {
			if !s.starts("DROP") && !s.starts("ALTER") && !s.starts("CREATE") && !s.starts("DO") {
				sql.WriteString(s.text)
				continue
			}
			names := s.anyMentions()
			if len(names) == 0 {
				if d.part.Scoped {
					continue
				}
			} else if !d.removes(s, names[0]) {
				continue
			}
			if s.starts("DROP") && slices.ContainsFunc([]string{"TABLE", "VIEW", "MATERIALIZED", "INDEX", "TRIGGER", "RULE", "POLICY", "STATISTICS"},
				func(word string) bool { return s.starts("DROP", word) }) || !s.starts("DROP") {
				sql.WriteString(s.text)
				continue
			}
			sql.WriteString(attempt(strings.TrimSpace(s.text), "  WHEN "+isStillUsed+" THEN NULL;\n"))
		}
	}
}

// removes reports whether what a removal names first is replaced.
func (d *division) removes(s statement, o engine.Object) bool {
	if s.starts("ALTER", "TABLE") && d.partKeys[engine.Object{Schema: o.Schema, Name: s.after("CONSTRAINT")}] {
		return false // it goes with its table
	}
	names := d.relations
	for _, word := range []string{"FUNCTION", "PROCEDURE", "AGGREGATE", "ROUTINE"} {
		if s.starts("DROP", word) {
			names = d.routines
		}
	}
	switch names[o] {
	case fateOut, fateNeeded:
		return false
	case fateKept, fateTried:
		return !slices.ContainsFunc(d.made[o], func(p *piece) bool { return p.needed })
	}
	return !d.part.Scoped || len(d.made[o]) > 0
}

// writeSequences writes the values of the sequences that are restored. One
// that others may use is never set back.
func (d *division) writeSequences(sql *strings.Builder, text string) {
	for _, e := range readEntries(text) {
		for _, s := range e.statements {
			names := s.anyMentions()
			if len(names) == 0 {
				sql.WriteString(s.text)
				continue
			}
			sequence := names[0]
			if d.isOut(sequence) {
				continue
			}
			shared := slices.ContainsFunc(d.made[sequence], func(p *piece) bool { return p.needed || p.shared() })
			if value, called, ok := s.setsSequence(); ok && shared {
				sql.WriteString("DO " + quoteLiteral(strings.NewReplacer("@value@", value, "@called@", called).Replace(advanceBody(sequence))) + ";\n")
				continue
			}
			sql.WriteString(s.text)
		}
	}
}

// setsSequence reads the value a statement gives a sequence:
// SELECT pg_catalog.setval('"public"."numbers"', 41, 't').
func (s statement) setsSequence() (value, called string, ok bool) {
	at := slices.IndexFunc(s.tokens, func(t token) bool { return t.is("setval") })
	if at < 0 || len(s.tokens) < at+8 {
		return "", "", false
	}
	args := s.tokens[at+1:]
	if !args[0].is("(") || args[1].kind != tokenString || !args[2].is(",") {
		return "", "", false
	}
	args = args[3:]
	if args[0].is("-") {
		value, args = "-", args[1:]
	}
	value += args[0].text
	if len(args) < 3 || !args[1].is(",") || (args[2].text != "t" && args[2].text != "f") || strings.Trim(value, "-0123456789") != "" {
		return "", "", false
	}
	return value, args[2].text, true
}
