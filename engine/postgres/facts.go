package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/siphon/engine"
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
	Ranges map[string]KeyRange
	// Generated are the columns of each table whose values the server
	// computes, which a load cannot write.
	Generated map[string][]string
	// Sequences are the sequences each table owns (its serial and identity
	// columns'), as a COPY of some of its rows must set them itself.
	Sequences map[string][]engine.Object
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

// KeyRange is the lowest and highest value of a table's integer key.
type KeyRange struct{ Low, High int64 }

// readsByQuery reports whether a table's rows are read with a query rather
// than pg_dump: pg_dump cannot filter rows, nor read part of a table.
func readsByQuery(work engine.TableWork, chunked bool) bool {
	return !work.Filter.IsZero() || chunked
}

// mayChunk reports whether a table is one to split into key ranges, before
// its range is known: only when structure moves (data alone loads in
// foreign-key order, one table at a time), only a table with more rows than
// a chunk and a single integer key, and never one whose rows are limited,
// as the newest rows are not a range.
func mayChunk(spec engine.Spec, work engine.TableWork) bool {
	read, _ := spec.Read.(engine.PerTable)
	table := work.Table
	if !spec.Content.Structure() || read.ChunkRows <= 0 || table.Rows <= read.ChunkRows ||
		work.Filter.Limit > 0 || len(table.PrimaryKey) != 1 {
		return false
	}
	column, _ := table.Column(table.PrimaryKey[0])
	return isInteger(column.Type)
}

// Facts gathers what the planner needs for spec.
func (s *Session) Facts(ctx context.Context, spec engine.Spec) (engine.Facts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	facts := Facts{}
	chosen := map[string]bool{}
	for _, work := range spec.Tables {
		chosen[work.Table.String()] = true
	}

	if _, snapshot := spec.Read.(engine.Snapshot); !snapshot && spec.Content.Data() {
		var queried []string
		for _, work := range spec.Tables {
			name := work.Table.String()
			chunk := mayChunk(spec, work)
			if chunk {
				key := work.Table.PrimaryKey[0]
				var low, high *int64
				query := "SELECT min(" + quoteIdent(key) + ")::bigint, max(" + quoteIdent(key) + ")::bigint FROM ONLY " + qualified(work.Table.Object)
				if err := s.conn.QueryRow(ctx, query).Scan(&low, &high); err != nil {
					// A query that fails is a table that cannot be read, which
					// the dump would find out later and less clearly.
					return nil, fmt.Errorf("postgresql: reading the key range of %s: %w", name, err)
				}
				if low != nil && high != nil {
					if facts.Ranges == nil {
						facts.Ranges = map[string]KeyRange{}
					}
					facts.Ranges[name] = KeyRange{Low: *low, High: *high}
				}
			}
			if readsByQuery(work, chunk) {
				queried = append(queried, name)
			}
		}
		if len(queried) > 0 {
			var err error
			if facts.Generated, err = s.generatedColumns(ctx, queried); err != nil {
				return nil, err
			}
			if facts.Sequences, err = s.ownedSequences(ctx, queried); err != nil {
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

	if len(spec.Tables) > 0 {
		triggers, err := s.triggers(ctx)
		if err != nil {
			return nil, err
		}
		for _, trigger := range triggers {
			if chosen[trigger.Table] {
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

// generatedColumns lists the columns the server computes, of the tables
// named.
func (s *Session) generatedColumns(ctx context.Context, tables []string) (map[string][]string, error) {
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
		if name := object(schema, table).String(); slices.Contains(tables, name) {
			generated[name] = append(generated[name], column)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing generated columns: %w", err)
	}
	return generated, nil
}

// ownedSequences lists the sequences the tables named own: those of their
// serial columns ('a', auto) and identity columns ('i', internal).
func (s *Session) ownedSequences(ctx context.Context, tables []string) (map[string][]engine.Object, error) {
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
		if slices.Contains(tables, name) {
			sequences[name] = append(sequences[name], object(schema, sequence))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing sequences: %w", err)
	}
	return sequences, nil
}

// references lists, for each table chosen, the other chosen tables its
// foreign keys point at.
func (s *Session) references(ctx context.Context, chosen map[string]bool) (map[string][]string, error) {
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
func (s *Session) outsideKeys(ctx context.Context, chosen map[string]bool) ([]OutsideKey, error) {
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
