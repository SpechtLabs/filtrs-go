package filtrs

// Error is an error reported by filt-rs, such as a syntax error in a filter
// expression. Message is filt-rs's own text, written to be shown to the
// person who wrote the filter: it names the line and column of the problem
// and suggests how to fix it.
type Error struct {
	// Expr is the filter expression the error is about.
	Expr string
	// Message is filt-rs's description of the error.
	Message string
}

func (e *Error) Error() string { return e.Message }
