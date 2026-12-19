package filtrs

import (
	"context"
	"fmt"
	"runtime"
)

// Node is one node of a parsed filter. It is one of Literal, Property, Call,
// Binary, Logical, Unary, Like and Regex, each as a pointer. Switch on the
// type to walk a tree:
//
//	switch n := node.(type) {
//	case *filtrs.Logical:
//		// n.Left, n.Operator, n.Right
//	case *filtrs.Property:
//		// n.Name
//	}
//
// Tree returns the root. Use it to turn a filter into another query
// language, such as the WHERE clause of a database query, when matching every
// object in Go would mean loading them all first.
type Node interface {
	node()
}

// The operators of Binary, as filt-rs writes them. A filt-rs release may add
// more, so treat an operator you don't know as unsupported rather than
// impossible.
const (
	OpEquals       = "=="
	OpNotEquals    = "!="
	OpGreater      = ">"
	OpLess         = "<"
	OpGreaterEqual = ">="
	OpLessEqual    = "<="
	OpContains     = "contains"
	OpContainsCs   = "contains_cs"
	OpIn           = "in"
	OpInCs         = "in_cs"
	OpStartsWith   = "startswith"
	OpStartsWithCs = "startswith_cs"
	OpEndsWith     = "endswith"
	OpEndsWithCs   = "endswith_cs"
	OpPlus         = "+"
	OpMinus        = "-"
)

// The operators of Logical and Unary.
const (
	OpAnd = "&&"
	OpOr  = "||"
	OpNot = "!"
)

// Literal is a value written in the filter, such as 42, "text", true, 5m or
// ["a", "b"].
type Literal struct {
	// Value is nil, a bool, a float64, a string, a time.Duration, or a
	// []any of these for a tuple.
	Value any
}

// Property is a reference to a property of the object being matched, such
// as repo.name.
type Property struct {
	// Name is the property as written.
	Name string
}

// Call is a call of a built-in function or of one passed to WithFunctions.
type Call struct {
	// Function is the function's name.
	Function string
	// Args are the arguments, as many as the function's arity.
	Args []Node
}

// Binary is a comparison, a membership test or arithmetic.
type Binary struct {
	// Left is the left operand.
	Left Node
	// Right is the right operand.
	Right Node
	// Operator is one of the Op constants up to OpMinus.
	Operator string
}

// Logical is && or ||. filt-rs evaluates Right only if Left doesn't decide
// the result.
type Logical struct {
	// Left is the left operand.
	Left Node
	// Right is the right operand.
	Right Node
	// Operator is OpAnd or OpOr.
	Operator string
}

// Unary is a negation.
type Unary struct {
	// Operand is what the operator applies to.
	Operand Node
	// Operator is OpNot.
	Operator string
}

// Like is a `like` or `like_cs` test of Operand against a glob pattern, in
// which * stands for any text and ? for one character.
type Like struct {
	// Operand is the value being tested.
	Operand Node
	// Pattern is the glob as written.
	Pattern string
	// CaseSensitive is set for like_cs.
	CaseSensitive bool
}

// Regex is a `matches` test of Operand against a regular expression.
type Regex struct {
	// Operand is the value being tested.
	Operand Node
	// Pattern is the regular expression as written.
	Pattern string
}

func (*Literal) node()  {}
func (*Property) node() {}
func (*Call) node()     {}
func (*Binary) node()   {}
func (*Logical) node()  {}
func (*Unary) node()    {}
func (*Like) node()     {}
func (*Regex) node()    {}

// The tags of the tree encoding shared with the shim (shim/src/lib.rs).
const (
	nodeLiteral  byte = 0
	nodeProperty byte = 1
	nodeCall     byte = 2
	nodeBinary   byte = 3
	nodeLogical  byte = 4
	nodeUnary    byte = 5
	nodeLike     byte = 6
	nodeRegex    byte = 7
)

// Tree returns the filter as filt-rs parsed it: operator precedence and
// parentheses are resolved, and patterns are the text between the quotes.
// The tree of the zero Filter is the literal true.
//
// Matching stays the job of Matches. A translation of the tree into another
// language is only as faithful as you make it: filt-rs compares strings
// without regard to case unless the operator ends in _cs, treats a missing
// property as null, and calls null, false, 0, "" and an empty tuple falsy.
func (f *Filter) Tree() (Node, error) {
	c, err := f.compiled()
	if err != nil {
		return nil, err
	}
	e, err := defaultEngine()
	if err != nil {
		return nil, err
	}

	var root Node
	err = e.with(context.Background(), func(ctx context.Context, inst *instance) error {
		var terr error
		root, terr = inst.readTree(ctx, c)
		return terr
	})
	runtime.KeepAlive(c)

	return root, err
}

// readTree asks this instance for the filter's tree and decodes it.
func (inst *instance) readTree(ctx context.Context, c *compiled) (Node, error) {
	h, err := inst.handle(ctx, c)
	if err != nil {
		return nil, err
	}
	res, err := inst.invoke(ctx, inst.tree, uint64(h))
	if err != nil {
		return nil, err
	}
	out, err := inst.out(ctx)
	if err != nil {
		return nil, err
	}
	if res < 0 {
		return nil, &Error{Expr: c.src, Message: string(out)}
	}

	r := &reader{buf: out}
	root, err := r.node(0)
	if err != nil {
		return nil, err
	}
	if len(r.buf) != 0 {
		return nil, fmt.Errorf("%w: %d bytes after the tree", errMalformed, len(r.buf))
	}
	return root, nil
}

// node decodes one node and everything below it. The parser bounds how deep
// a filter nests, and maxTreeDepth guards against a module that doesn't.
func (r *reader) node(depth int) (Node, error) {
	if depth > maxTreeDepth {
		return nil, fmt.Errorf("%w: the tree is nested too deeply", errMalformed)
	}

	tag, err := r.bytes(1)
	if err != nil {
		return nil, err
	}

	switch tag[0] {
	case nodeLiteral:
		v, err := r.value()
		return &Literal{Value: v}, err
	case nodeProperty:
		name, err := r.string()
		return &Property{Name: name}, err
	case nodeCall:
		return r.call(depth)
	case nodeBinary:
		op, left, right, err := r.pair(depth)
		return &Binary{Left: left, Right: right, Operator: op}, err
	case nodeLogical:
		op, left, right, err := r.pair(depth)
		return &Logical{Left: left, Right: right, Operator: op}, err
	case nodeUnary:
		op, err := r.string()
		if err != nil {
			return nil, err
		}
		operand, err := r.node(depth + 1)
		return &Unary{Operand: operand, Operator: op}, err
	case nodeLike:
		cs, err := r.bytes(1)
		if err != nil {
			return nil, err
		}
		pattern, operand, err := r.pattern(depth)
		return &Like{Operand: operand, Pattern: pattern, CaseSensitive: cs[0] != 0}, err
	case nodeRegex:
		pattern, operand, err := r.pattern(depth)
		return &Regex{Operand: operand, Pattern: pattern}, err
	default:
		return nil, fmt.Errorf("%w: unknown node %d", errMalformed, tag[0])
	}
}

// maxTreeDepth is far above what filt-rs's parser accepts.
const maxTreeDepth = 10_000

func (r *reader) call(depth int) (Node, error) {
	name, err := r.string()
	if err != nil {
		return nil, err
	}
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	args := make([]Node, 0, min(int(n), len(r.buf)))
	for range n {
		arg, err := r.node(depth + 1)
		if err != nil {
			return nil, err
		}
		args = append(args, arg)
	}
	return &Call{Function: name, Args: args}, nil
}

// pair reads an operator and its two operands.
func (r *reader) pair(depth int) (op string, left, right Node, err error) {
	if op, err = r.string(); err != nil {
		return "", nil, nil, err
	}
	if left, err = r.node(depth + 1); err != nil {
		return "", nil, nil, err
	}
	right, err = r.node(depth + 1)
	return op, left, right, err
}

// pattern reads a pattern and the operand it is tested against.
func (r *reader) pattern(depth int) (string, Node, error) {
	pattern, err := r.string()
	if err != nil {
		return "", nil, err
	}
	operand, err := r.node(depth + 1)
	return pattern, operand, err
}
