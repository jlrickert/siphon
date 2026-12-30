package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
)

// Facts is what a PostgreSQL session gathers about the source for its
// planner, so that planning touches no database. Tables are named by their
// Object.String. Each field is filled only when the spec needs it.
type Facts struct {
	// Excluded are the source's tables and views that a move with Others
	// leaves out: pg_dump takes the whole database less --exclude-table for
	// each of them.
	Excluded []engine.Object
	// Ranges are the lowest and highest keys of the tables a spec may split
	// into chunks.
	Ranges map[string]enginekit.KeyRange
	// Dumped are the spec's tables whose rows only pg_dump writes right: of
	// an extension's table it knows which rows are the user's, and those of
	// a hash partition it can load through the partitioned table, as a
	// value's hash may differ between servers.
	Dumped []string
	// Generated are the columns of each table whose values the server
	// computes, which a load cannot write.
	Generated map[string][]string
	// Sequences are the sequences each table owns (its serial and identity
	// columns'), as a COPY of its rows must set them itself.
	Sequences map[string][]engine.Object
	// Loose are the sequences no column owns, which move with the rest of
	// the database, and whose values no table's rows bring.
	Loose []engine.Object
	// LargeObjects is whether the database holds large objects, which are
	// in no table, so only a snapshot of the whole database has them.
	LargeObjects bool
	// References are, for each table of the spec, the other tables of the
	// spec its foreign keys point at: the order rows load in when the
	// destination's keys are in force.
	References map[string][]string
	// Outside are the foreign keys of the spec's tables to tables that are
	// not in it.
	Outside []OutsideKey
	// Triggers are the source's triggers on the spec's tables, which are
	// moved with their tables whether asked for or not, and which fire for
	// every row loaded when the destination has them too.
	Triggers []engine.Trigger
}

// readsByQuery reports whether a table's rows are read with a query rather
// than pg_dump. Every pg_dump reads the whole catalog before a row, so with
// many tables most of a move would be that.
func (f Facts) readsByQuery(work engine.TableWork) bool {
	name := work.Table.String()
	return !work.Filter.IsZero() ||
		(!slices.Contains(f.Dumped, name) && len(work.Table.Columns) > len(f.Generated[name]))
}

// chunkKey is the column a table may be split into key ranges by. A move
// without structure loads in foreign-key order, one table at a time, and
// splits none.
func chunkKey(spec engine.Spec, work engine.TableWork) (string, bool) {
	if !spec.Content.Structure() {
		return "", false
	}
	return enginekit.ChunkKey(spec, work, isInteger)
}

// Facts gathers what the planner needs for spec.
func (s *session) Facts(ctx context.Context, spec engine.Spec) (engine.Facts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	facts := Facts{}
	chosen := map[string]bool{}
	for _, work := range spec.Tables {
		chosen[work.Table.String()] = true
	}

	if _, snapshot := spec.Read.(engine.Snapshot); !snapshot && spec.Content.Data() {
		for _, work := range spec.Tables {
			name := work.Table.String()
			key, chunk := chunkKey(spec, work)
			if chunk {
				var low, high *int64
				query := "SELECT min(" + quoteIdent(key) + ")::bigint, max(" + quoteIdent(key) + ")::bigint FROM ONLY " + qualified(work.Table.Object)
				if err := s.conn.QueryRow(ctx, query).Scan(&low, &high); err != nil {
					// A query that fails is a table that cannot be read, which
					// the dump would find out later and less clearly.
					return nil, fmt.Errorf("postgresql: reading the key range of %s: %w", name, err)
				}
				if low != nil && high != nil {
					if facts.Ranges == nil {
						facts.Ranges = map[string]enginekit.KeyRange{}
					}
					facts.Ranges[name] = enginekit.KeyRange{Low: *low, High: *high}
				}
			}
		}
		if len(spec.Tables) > 0 {
			var err error
			if facts.Dumped, err = s.dumpedTables(ctx, chosen); err != nil {
				return nil, err
			}
			if facts.Generated, err = s.generatedColumns(ctx, chosen); err != nil {
				return nil, err
			}
			if facts.Sequences, err = s.ownedSequences(ctx, chosen); err != nil {
				return nil, err
			}
		}
		if !spec.Content.Structure() && len(spec.Tables) > 1 {
			var err error
			if facts.References, err = s.references(ctx, chosen); err != nil {
				return nil, err
			}
		}
	}

	if spec.Content.Data() {
		if err := s.conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_largeobject_metadata)").Scan(&facts.LargeObjects); err != nil {
			return nil, fmt.Errorf("postgresql: looking for large objects: %w", err)
		}
	}
	if spec.Others && spec.Content == engine.ContentAll {
		var err error
		if facts.Loose, err = s.looseSequences(ctx); err != nil {
			return nil, err
		}
	}

	if len(spec.Tables) > 0 {
		triggers, err := s.triggers(ctx)
		if err != nil {
			return nil, err
		}
		for _, trigger := range triggers {
			if chosen[trigger.Table.String()] {
				facts.Triggers = append(facts.Triggers, trigger)
			}
		}
	}

	if spec.Content.Structure() && len(spec.Tables) > 0 {
		var err error
		if facts.Outside, err = s.outsideKeys(ctx, chosen); err != nil {
			return nil, err
		}
	}

	if spec.Others {
		views := map[string]bool{}
		for _, view := range spec.Views {
			views[view.String()] = true
		}
		err := s.each(ctx, `
			SELECT n.nspname, c.relname, c.relkind::text
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm') AND `+userSchemas+`
			  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')
			ORDER BY n.nspname, c.relname`, func(rows pgx.Rows) error {
			var schema, name, kind string
			if err := rows.Scan(&schema, &name, &kind); err != nil {
				return err
			}
			o := object(schema, name)
			if kind == "v" || kind == "m" {
				if !views[o.String()] {
					facts.Excluded = append(facts.Excluded, o)
				}
			} else if !chosen[o.String()] {
				facts.Excluded = append(facts.Excluded, o)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("postgresql: listing what is left out: %w", err)
		}
	}
	return facts, nil
}

// dumpedTables lists the tables chosen that belong to an extension or are a
// partition by hash, however far up.
func (s *session) dumpedTables(ctx context.Context, chosen map[string]bool) ([]string, error) {
	var tables []string
	err := s.each(ctx, `
		SELECT n.nspname, c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND `+userSchemas+` AND (
			EXISTS (SELECT 1 FROM pg_depend d
				WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
			OR (c.relispartition AND EXISTS (SELECT 1 FROM pg_partition_ancestors(c.oid) a
				JOIN pg_partitioned_table t ON t.partrelid = a.relid WHERE t.partstrat = 'h')))
		ORDER BY n.nspname, c.relname`, func(rows pgx.Rows) error {
		var schema, table string
		if err := rows.Scan(&schema, &table); err != nil {
			return err
		}
		if name := object(schema, table).String(); chosen[name] {
			tables = append(tables, name)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing tables that pg_dump reads: %w", err)
	}
	return tables, nil
}

// generatedColumns lists the columns the server computes, of the tables
// chosen.
func (s *session) generatedColumns(ctx context.Context, chosen map[string]bool) (map[string][]string, error) {
	generated := map[string][]string{}
	err := s.each(ctx, `
		SELECT n.nspname, c.relname, a.attname
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated <> '' AND `+userSchemas+`
		ORDER BY n.nspname, c.relname, a.attnum`, func(rows pgx.Rows) error {
		var schema, table, column string
		if err := rows.Scan(&schema, &table, &column); err != nil {
			return err
		}
		if name := object(schema, table).String(); chosen[name] {
			generated[name] = append(generated[name], column)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing generated columns: %w", err)
	}
	return generated, nil
}

// ownedSequences lists the sequences the tables chosen own: those of their
// serial columns ('a', auto) and identity columns ('i', internal).
func (s *session) ownedSequences(ctx context.Context, chosen map[string]bool) (map[string][]engine.Object, error) {
	sequences := map[string][]engine.Object{}
	err := s.each(ctx, `
		SELECT tn.nspname, t.relname, sn.nspname, sq.relname
		FROM pg_depend d
		JOIN pg_class sq ON sq.oid = d.objid AND sq.relkind = 'S'
		JOIN pg_namespace sn ON sn.oid = sq.relnamespace
		JOIN pg_class t ON t.oid = d.refobjid
		JOIN pg_namespace tn ON tn.oid = t.relnamespace
		WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.refclassid = 'pg_catalog.pg_class'::regclass
		  AND d.deptype IN ('a', 'i')
		ORDER BY tn.nspname, t.relname, sn.nspname, sq.relname`, func(rows pgx.Rows) error {
		var tableSchema, table, schema, sequence string
		if err := rows.Scan(&tableSchema, &table, &schema, &sequence); err != nil {
			return err
		}
		name := object(tableSchema, table).String()
		if chosen[name] {
			sequences[name] = append(sequences[name], object(schema, sequence))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing sequences: %w", err)
	}
	return sequences, nil
}

// looseSequences lists the sequences no column owns.
func (s *session) looseSequences(ctx context.Context) ([]engine.Object, error) {
	var sequences []engine.Object
	err := s.each(ctx, `
		SELECT n.nspname, c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'S' AND `+userSchemas+` AND NOT EXISTS (SELECT 1 FROM pg_depend d
			WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i', 'e'))
		ORDER BY n.nspname, c.relname`, func(rows pgx.Rows) error {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			return err
		}
		sequences = append(sequences, object(schema, name))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing sequences: %w", err)
	}
	return sequences, nil
}

// references lists, for each table chosen, the other chosen tables its
// foreign keys point at.
func (s *session) references(ctx context.Context, chosen map[string]bool) (map[string][]string, error) {
	refers := map[string][]string{}
	err := s.each(ctx, `
		SELECT cn.nspname, c.relname, pn.nspname, p.relname
		FROM pg_constraint k
		JOIN pg_class c ON c.oid = k.conrelid
		JOIN pg_namespace cn ON cn.oid = c.relnamespace
		JOIN pg_class p ON p.oid = k.confrelid
		JOIN pg_namespace pn ON pn.oid = p.relnamespace
		WHERE k.contype = 'f' AND k.conrelid <> k.confrelid
		ORDER BY cn.nspname, c.relname, pn.nspname, p.relname`, func(rows pgx.Rows) error {
		var childSchema, child, parentSchema, parent string
		if err := rows.Scan(&childSchema, &child, &parentSchema, &parent); err != nil {
			return err
		}
		from, to := object(childSchema, child).String(), object(parentSchema, parent).String()
		if chosen[from] && chosen[to] && !slices.Contains(refers[from], to) {
			refers[from] = append(refers[from], to)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing foreign keys: %w", err)
	}
	return refers, nil
}

// outsideKeys lists the foreign keys of the tables chosen to tables that
// are not. Those that a partitioned table's keys make for its partitions
// (conparentid) are not in a dump.
func (s *session) outsideKeys(ctx context.Context, chosen map[string]bool) ([]OutsideKey, error) {
	var keys []OutsideKey
	err := s.each(ctx, `
		SELECT k.conname, cn.nspname, c.relname, pn.nspname, p.relname
		FROM pg_constraint k
		JOIN pg_class c ON c.oid = k.conrelid
		JOIN pg_namespace cn ON cn.oid = c.relnamespace
		JOIN pg_class p ON p.oid = k.confrelid
		JOIN pg_namespace pn ON pn.oid = p.relnamespace
		WHERE k.contype = 'f' AND k.conparentid = 0
		ORDER BY cn.nspname, c.relname, k.conname`, func(rows pgx.Rows) error {
		var name, childSchema, child, parentSchema, parent string
		if err := rows.Scan(&name, &childSchema, &child, &parentSchema, &parent); err != nil {
			return err
		}
		from, to := object(childSchema, child), object(parentSchema, parent)
		if chosen[from.String()] && !chosen[to.String()] {
			keys = append(keys, OutsideKey{Name: name, Table: from, To: to})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing foreign keys: %w", err)
	}
	return keys, nil
}
