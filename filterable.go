package filtrs

// Filterable is an object a filter can be matched against: it returns the
// value of each property a filter references. Unknown properties return nil,
// which the language reads as null.
//
// Get may return:
//
//   - nil, for null
//   - bool
//   - any integer or float type, as a number (filt-rs numbers are float64)
//   - string, or Secret for a value that must never be printed
//   - time.Time, as a datetime, and time.Duration, as a duration
//   - a slice or array of any of these, as a tuple
//   - a pointer to any of these (nil reads as null)
//   - a named type whose underlying type is one of these (type Status string)
//   - a Valuer, which converts itself
//
// Anything else (maps, structs, channels) makes Matches fail with
// ErrUnsupportedValue.
//
// Get is called during Matches, from the goroutine that called it.
type Filterable interface {
	Get(key string) any
}

// Map is a Filterable whose properties are its keys, for objects that are
// already a bag of values: Map{"repo.name": "grey", "repo.stars": 87}.
type Map map[string]any

// Get returns m[key].
func (m Map) Get(key string) any { return m[key] }

// FilterableFunc adapts a function to Filterable.
type FilterableFunc func(key string) any

// Get returns f(key).
func (f FilterableFunc) Get(key string) any { return f(key) }
