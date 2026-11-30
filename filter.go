// Package filtrs brings the filt-rs filter expression language
// (https://github.com/SierraSoftworks/filters) to Go.
//
// It doesn't re-implement the language: the package embeds filt-rs itself,
// compiled to WebAssembly, and runs it with wazero, a WebAssembly runtime
// written in pure Go. No cgo, no shared library, and every platform Go builds
// for works. Filters parse, evaluate and fail exactly as they do in Rust.
//
//	filter, err := filtrs.Parse(`repo.public && repo.stars >= 50`)
//	if err != nil {
//		return err // a friendly, multi-line message from filt-rs
//	}
//
//	ok, err := filter.Matches(filtrs.Map{"repo.public": true, "repo.stars": 87})
//
// Implement Filterable to expose your own objects' properties. The language
// itself is documented in filt-rs's README.
package filtrs

import (
	"context"
	"runtime"
	"slices"
	"sync"
)

// Filter is a parsed filter expression. It is safe for concurrent use.
//
// The zero Filter matches everything, like filt-rs's default filter `true`,
// so an optional filter field in a configuration struct needs no special
// casing. Filter implements encoding.TextMarshaler and TextUnmarshaler, so it
// decodes from JSON, YAML or TOML strings directly.
type Filter struct {
	c *compiled
}

// compiled is shared by copies of a Filter; when the last copy is collected,
// the filter is freed in every wasm instance that parsed it.
type compiled struct {
	src   string
	fns   []Function
	props []string
	id    uint64
}

// matchAll backs the zero Filter.
var matchAll = sync.OnceValues(func() (*compiled, error) { return parse("true", nil) })

// Option configures Parse.
type Option func(*options)

type options struct {
	fns []Function
}

// WithFunctions makes functions available to the filter, in addition to the
// built-in ones (now, ago, datetime, trim). On a name collision the built-in
// function wins, as in filt-rs. A filter that calls an unknown function, or
// passes the wrong number of arguments, fails to parse.
func WithFunctions(fns ...Function) Option {
	return func(o *options) { o.fns = append(o.fns, fns...) }
}

// Parse parses a filter expression. Syntax errors are returned as *Error,
// whose message comes from filt-rs and says where the problem is and how to
// fix it.
func Parse(expr string, opts ...Option) (*Filter, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	c, err := parse(expr, slices.Clone(o.fns))
	if err != nil {
		return nil, err
	}
	return &Filter{c: c}, nil
}

// MustParse is Parse for expressions known to be valid; it panics on error.
func MustParse(expr string, opts ...Option) *Filter {
	f, err := Parse(expr, opts...)
	if err != nil {
		panic(err)
	}
	return f
}

func parse(expr string, fns []Function) (*compiled, error) {
	e, err := defaultEngine()
	if err != nil {
		return nil, err
	}

	c := &compiled{src: expr, fns: fns, id: nextFilterID.Add(1)}
	err = e.with(context.Background(), func(ctx context.Context, inst *instance) error {
		h, herr := inst.handle(ctx, c)
		if herr != nil {
			return herr
		}
		var perr error
		c.props, perr = inst.propertyNames(ctx, h)
		return perr
	})
	if err != nil {
		return nil, err
	}

	runtime.AddCleanup(c, e.forget, c.id)
	return c, nil
}

func (f *Filter) compiled() (*compiled, error) {
	if f == nil || f.c == nil {
		return matchAll()
	}
	return f.c, nil
}

// Matches reports whether target matches the filter: whether the expression
// evaluates to a truthy value. Properties are looked up lazily, so a
// short-circuited && or || never asks for the properties it skips.
//
// It returns an error wrapping ErrUnsupportedValue if target, or a Function,
// produced a value the language has no type for. A panic in target's Get or
// in a Function propagates to the caller.
func (f *Filter) Matches(target Filterable) (bool, error) {
	c, err := f.compiled()
	if err != nil {
		return false, err
	}
	e, err := defaultEngine()
	if err != nil {
		return false, err
	}

	if target == nil {
		target = Map(nil)
	}
	call := &matchCall{target: target, fns: c.fns}
	var matched bool
	err = e.with(context.Background(), func(ctx context.Context, inst *instance) error {
		h, herr := inst.handle(ctx, c)
		if herr != nil {
			return herr
		}

		inst.call = call
		defer func() { inst.call, inst.staged = nil, nil }()

		res, ierr := inst.invoke(ctx, inst.matches, uint64(h))
		if ierr != nil {
			return ierr
		}
		if res < 0 {
			msg, oerr := inst.out(ctx)
			if oerr != nil {
				return oerr
			}
			return &Error{Expr: c.src, Message: string(msg)}
		}
		matched = res == 1
		return nil
	})
	runtime.KeepAlive(c)

	if call.didPanic {
		panic(call.panicked)
	}
	if err != nil {
		return false, err
	}
	if call.err != nil {
		return false, call.err
	}
	return matched, nil
}

// Properties returns the distinct property names the filter references,
// sorted. Use it to validate a user's filter against the properties your
// objects have, or to fetch only those.
func (f *Filter) Properties() []string {
	c, err := f.compiled()
	if err != nil {
		return nil
	}
	return slices.Clone(c.props)
}

// String returns the filter expression as written.
func (f *Filter) String() string {
	if f == nil || f.c == nil {
		return "true"
	}
	return f.c.src
}

// MarshalText returns the filter expression.
func (f Filter) MarshalText() ([]byte, error) {
	return []byte(f.String()), nil
}

// UnmarshalText parses text as a filter expression, with only the built-in
// functions available. For custom functions, decode into a string and call
// Parse with WithFunctions.
func (f *Filter) UnmarshalText(text []byte) error {
	parsed, err := Parse(string(text))
	if err != nil {
		return err
	}
	*f = *parsed
	return nil
}

// UpstreamVersion returns the version of filt-rs embedded in this package.
func UpstreamVersion() string {
	e, err := defaultEngine()
	if err != nil {
		return "unknown"
	}
	var v string
	_ = e.with(context.Background(), func(ctx context.Context, inst *instance) error {
		if _, err := inst.invoke(ctx, inst.version); err != nil {
			return err
		}
		out, err := inst.out(ctx)
		v = string(out)
		return err
	})
	if v == "" {
		return "unknown"
	}
	return v
}

func (inst *instance) propertyNames(ctx context.Context, h uint32) ([]string, error) {
	if _, err := inst.invoke(ctx, inst.properties, uint64(h)); err != nil {
		return nil, err
	}
	out, err := inst.out(ctx)
	if err != nil {
		return nil, err
	}
	r := &reader{buf: out}
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, min(int(n), len(out)))
	for range n {
		s, err := r.string()
		if err != nil {
			return nil, err
		}
		names = append(names, s)
	}
	return names, nil
}
