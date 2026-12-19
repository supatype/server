package tablefeed

// Embed is one table a request pulls in through select=, and the table it is embedded under.
type Embed struct {
	// Parent is the table of the enclosing level: the path's table for a first-level embed.
	Parent, Table string
	// Hints are the `!` parts after the name, which pick a relationship or a join type.
	Hints []string
}

// ColumnUse is a name the request reads from a table: a select item, a filter or an order term. A name
// that is not a column of the table is a computed field, a function of the row that can read anything.
type ColumnUse struct{ Table, Name string }

// Read is what a REST GET reads, as far as the request itself says.
type Read struct {
	Table   string
	Embeds  []Embed
	Columns []ColumnUse
}

// tables is every table the read names, the path's first.
func (r Read) tables() []string {
	out := []string{r.Table}
	for _, e := range r.Embeds {
		out = append(out, e.Table)
	}
	return out
}
