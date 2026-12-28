package research

// Table is the entire data boundary of the isolated worker. Only scalar cells
// cross it; dates and times are explicit strings, never host-local time.
type Table struct {
	Columns []string `json:"columns"`
	Types   []string `json:"types"`
	Rows    [][]any  `json:"rows"`
}
