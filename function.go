package filtrs

// Function is a function written in Go that filters can call, like filt-rs's
// Function trait. Pass functions to Parse with WithFunctions.
type Function interface {
	// Name is how filters call the function.
	Name() string
	// Arity is the exact number of arguments the function takes; filt-rs
	// checks every call against it when the filter is parsed.
	Arity() int
	// Call evaluates the function. args holds exactly Arity values, each one
	// of nil, bool, float64, string, Secret, time.Time, time.Duration or
	// []any. The result may be any value Filterable.Get may return.
	Call(args []any) any
}

// NewFunction returns a Function with the given name and arity.
//
//	reverse := filtrs.NewFunction("reverse", 1, func(args []any) any {
//		s, ok := args[0].(string)
//		if !ok {
//			return nil
//		}
//		r := []rune(s)
//		slices.Reverse(r)
//		return string(r)
//	})
func NewFunction(name string, arity int, call func(args []any) any) Function {
	return &function{name: name, arity: arity, call: call}
}

type function struct {
	call  func(args []any) any
	name  string
	arity int
}

func (f *function) Name() string        { return f.name }
func (f *function) Arity() int          { return f.arity }
func (f *function) Call(args []any) any { return f.call(args) }
