package enginekit_test

import (
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/stretchr/testify/require"
)

func TestSplitRange(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"`id` < 101", "`id` >= 101 AND `id` < 201", "`id` >= 201"},
		enginekit.SplitRange("`id`", 1, 300, 300_000, 100_000))
	// Fewer keys than chunks wanted.
	require.Equal(t, []string{"`id` < 6", "`id` >= 6"}, enginekit.SplitRange("`id`", 5, 6, 1_000_000, 10))
	require.Nil(t, enginekit.SplitRange("`id`", 7, 7, 1_000_000, 10))
	require.Nil(t, enginekit.SplitRange("`id`", 1, 1000, 50, 100))
	require.Nil(t, enginekit.SplitRange("`id`", 1, 1000, 5000, 0))
	require.Nil(t, enginekit.SplitRange("`id`", 10, 1, 5000, 10))
	// Never more than MaxChunks, and the extremes do not overflow.
	wide := enginekit.SplitRange("`id`", -1<<62, 1<<62, 1<<40, 1)
	require.Len(t, wide, enginekit.MaxChunks)
}

func TestChunkKey(t *testing.T) {
	t.Parallel()
	isInteger := func(columnType string) bool { return columnType == "int" }
	table := engine.Table{
		Object: engine.Object{Name: "orders"}, Rows: 1000, PrimaryKey: []string{"id"},
		Columns: []engine.Column{{Name: "id", Type: "int"}, {Name: "code", Type: "text"}},
	}
	split := engine.Spec{Content: engine.ContentAll, Read: engine.PerTable{ChunkRows: 100}}
	key, ok := enginekit.ChunkKey(split, engine.TableWork{Table: table}, isInteger)
	require.True(t, ok)
	require.Equal(t, "id", key)

	whole := map[string]func(spec *engine.Spec, work *engine.TableWork){
		"a snapshot":        func(spec *engine.Spec, _ *engine.TableWork) { spec.Read = engine.Snapshot{} },
		"no chunk size":     func(spec *engine.Spec, _ *engine.TableWork) { spec.Read = engine.PerTable{} },
		"no rows move":      func(spec *engine.Spec, _ *engine.TableWork) { spec.Content = engine.ContentStructure },
		"few rows":          func(_ *engine.Spec, work *engine.TableWork) { work.Table.Rows = 100 },
		"the last rows":     func(_ *engine.Spec, work *engine.TableWork) { work.Filter.Limit = 5 },
		"no key":            func(_ *engine.Spec, work *engine.TableWork) { work.Table.PrimaryKey = nil },
		"a key of two":      func(_ *engine.Spec, work *engine.TableWork) { work.Table.PrimaryKey = []string{"id", "code"} },
		"a key not integer": func(_ *engine.Spec, work *engine.TableWork) { work.Table.PrimaryKey = []string{"code"} },
	}
	for name, change := range whole {
		spec, work := split, engine.TableWork{Table: table}
		change(&spec, &work)
		_, ok := enginekit.ChunkKey(spec, work, isInteger)
		require.False(t, ok, name)
	}
}
