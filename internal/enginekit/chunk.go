package enginekit

import (
	"fmt"
	"math"

	"github.com/jlrickert/siphon/engine"
)

// MaxChunks bounds how many ranges one table is split into.
const MaxChunks = 256

// SplitRange returns SQL conditions that cut the integer key range
// [low, high] into ranges of about chunkRows rows each, assuming keys are
// spread evenly. key is the column as it is written in SQL, quoted. The first
// and last ranges are open-ended, so rows outside the range seen at planning
// are still moved. It returns nil when the table should move in one piece.
func SplitRange(key string, low, high, rows, chunkRows int64) []string {
	if chunkRows <= 0 || high < low {
		return nil
	}
	span := float64(high) - float64(low) + 1
	count := int64(math.Ceil(float64(rows) / float64(chunkRows)))
	count = min(count, MaxChunks, int64(min(span, MaxChunks)))
	if count < 2 {
		return nil
	}
	step := int64(math.Ceil(span / float64(count)))
	ranges := make([]string, 0, count)
	for i := range count {
		from, to := low+i*step, low+(i+1)*step
		switch i {
		case 0:
			ranges = append(ranges, fmt.Sprintf("%s < %d", key, to))
		case count - 1:
			ranges = append(ranges, fmt.Sprintf("%s >= %d", key, from))
		default:
			ranges = append(ranges, fmt.Sprintf("%s >= %d AND %s < %d", key, from, key, to))
		}
	}
	return ranges
}

// KeyRange is the span of a table's integer primary key.
type KeyRange struct {
	Low, High int64
}

// ChunkKey returns the column a table of spec is split by, when it is split
// at all: rows move and are read per table, there are more of them than a
// chunk holds, they have no limit (the newest rows are not a range), and the
// primary key is one integer column.
func ChunkKey(spec engine.Spec, work engine.TableWork, isInteger func(columnType string) bool) (string, bool) {
	read, _ := spec.Read.(engine.PerTable)
	table := work.Table
	if !spec.Content.Data() || read.ChunkRows <= 0 || table.Rows <= read.ChunkRows ||
		work.Filter.Limit > 0 || len(table.PrimaryKey) != 1 {
		return "", false
	}
	key := table.PrimaryKey[0]
	column, ok := table.Column(key)
	return key, ok && isInteger(column.Type)
}
