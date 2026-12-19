package filtrs

import (
	"encoding/binary"
	"errors"
	"testing"
)

// encoded builds a tree by hand that has every kind of node:
// f(a) like_cs "x*" && (!(b matches "y") || 1 == c).
func encoded() []byte {
	str := func(buf []byte, s string) []byte { return appendString(buf, s) }

	buf := []byte{nodeLogical}
	buf = str(buf, OpAnd)

	buf = append(buf, nodeLike, 1)
	buf = str(buf, "x*")
	buf = append(buf, nodeCall)
	buf = str(buf, "f")
	buf = binary.LittleEndian.AppendUint32(buf, 1)
	buf = append(buf, nodeProperty)
	buf = str(buf, "a")

	buf = append(buf, nodeLogical)
	buf = str(buf, OpOr)
	buf = append(buf, nodeUnary)
	buf = str(buf, OpNot)
	buf = append(buf, nodeRegex)
	buf = str(buf, "y")
	buf = append(buf, nodeProperty)
	buf = str(buf, "b")
	buf = append(buf, nodeBinary)
	buf = str(buf, OpEquals)
	buf = append(buf, nodeLiteral)
	buf = appendNumber(buf, 1)
	buf = append(buf, nodeProperty)
	buf = str(buf, "c")

	return buf
}

func TestDecodeTree(t *testing.T) {
	buf := encoded()

	r := &reader{buf: buf}
	root, err := r.node(0)
	if err != nil || len(r.buf) != 0 {
		t.Fatalf("node() = %v, with %d bytes left", err, len(r.buf))
	}

	and, ok := root.(*Logical)
	if !ok || and.Operator != OpAnd {
		t.Fatalf("root = %#v, want &&", root)
	}
	like, ok := and.Left.(*Like)
	if !ok || !like.CaseSensitive || like.Pattern != "x*" {
		t.Errorf("left = %#v, want like_cs x*", and.Left)
	}

	// Only these eight types are nodes.
	for _, n := range []Node{&Literal{}, &Property{}, &Call{}, &Binary{}, &Logical{}, &Unary{}, &Like{}, &Regex{}} {
		n.node()
	}
}

// A tree that ends early, wherever it ends, is an error and never a panic.
func TestDecodeTruncatedTree(t *testing.T) {
	buf := encoded()

	for n := range len(buf) {
		r := &reader{buf: buf[:n]}
		if _, err := r.node(0); !errors.Is(err, errMalformed) {
			t.Errorf("node() of the first %d bytes = %v, want errMalformed", n, err)
		}
	}
}

func TestDecodeUnknownNode(t *testing.T) {
	r := &reader{buf: []byte{200}}
	if _, err := r.node(0); !errors.Is(err, errMalformed) {
		t.Errorf("node() = %v, want errMalformed", err)
	}
}

func TestDecodeTreeTooDeep(t *testing.T) {
	var buf []byte
	for range maxTreeDepth + 2 {
		buf = append(buf, nodeUnary)
		buf = appendString(buf, OpNot)
	}
	buf = append(buf, nodeProperty)
	buf = appendString(buf, "a")

	r := &reader{buf: buf}
	if _, err := r.node(0); !errors.Is(err, errMalformed) {
		t.Errorf("node() = %v, want errMalformed", err)
	}
}
