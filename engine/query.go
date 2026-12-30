package engine

// NullText is how a NULL value is written in a QueryResult.
const NullText = "NULL"

// QueryOptions says how a statement is run.
type QueryOptions struct {
	// ReadOnly has the server refuse anything that writes. It rests on the
	// server (a READ ONLY transaction, a file opened read-only), never on a
	// reading of the statement.
	ReadOnly bool
	// Write runs the statement for its effect, not its rows; the result then
	// carries how many rows it affected.
	Write bool
	// MaxRows is how many rows are returned at most; zero is all of them.
	// The rest of a ReadOnly statement's are not read from the server, at
	// the cost of its connection. Other statements run to their end.
	MaxRows int
}

// QueryResult is what a statement returned, every value as text and NULL as
// NullText.
type QueryResult struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
	// Truncated: there were more rows than MaxRows.
	Truncated bool `json:"truncated,omitempty"`
	// Affected is how many rows a statement that writes changed.
	Affected int64 `json:"affected,omitempty"`
}
