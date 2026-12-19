package filtrs_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	filtrs "github.com/spechtlabs/filtrs-go"
)

// dump writes a tree as an s-expression, so that a test can compare it with
// one line of text.
func dump(node filtrs.Node) string {
	switch n := node.(type) {
	case *filtrs.Literal:
		return fmt.Sprintf("%#v", n.Value)
	case *filtrs.Property:
		return n.Name
	case *filtrs.Call:
		parts := []string{"call", n.Function}
		for _, arg := range n.Args {
			parts = append(parts, dump(arg))
		}
		return "(" + strings.Join(parts, " ") + ")"
	case *filtrs.Binary:
		return "(" + n.Operator + " " + dump(n.Left) + " " + dump(n.Right) + ")"
	case *filtrs.Logical:
		return "(" + n.Operator + " " + dump(n.Left) + " " + dump(n.Right) + ")"
	case *filtrs.Unary:
		return "(" + n.Operator + " " + dump(n.Operand) + ")"
	case *filtrs.Like:
		op := "like"
		if n.CaseSensitive {
			op = "like_cs"
		}
		return fmt.Sprintf("(%s %s %q)", op, dump(n.Operand), n.Pattern)
	case *filtrs.Regex:
		return fmt.Sprintf("(matches %s %q)", dump(n.Operand), n.Pattern)
	default:
		return fmt.Sprintf("<unknown %T>", node)
	}
}

func TestTree(t *testing.T) {
	double := filtrs.NewFunction("double", 1, func(args []any) any { return args[0] })

	tests := []struct {
		name string
		expr string
		want string
	}{
		{"comparison", `repo.stars >= 50`, `(>= repo.stars 50)`},
		{"and binds tighter than or", `a || b && c`, `(|| a (&& b c))`},
		{"parentheses", `(a || b) && c`, `(&& (|| a b) c)`},
		{"not", `!repo.fork`, `(! repo.fork)`},
		{"strings", `repo.name == "Git-Tool"`, `(== repo.name "Git-Tool")`},
		{"null and booleans", `a == null || b != true`, `(|| (== a <nil>) (!= b true))`},
		{"tuple", `repo.name in ["a", "b"]`, `(in repo.name []interface {}{"a", "b"})`},
		{"case-sensitive operators", `a contains_cs "x" && b startswith_cs "y" && c endswith "z"`,
			`(&& (&& (contains_cs a "x") (startswith_cs b "y")) (endswith c "z"))`},
		{"like", `branch.name like "feat/*"`, `(like branch.name "feat/*")`},
		{"like_cs", `branch.name like_cs "Feat/?"`, `(like_cs branch.name "Feat/?")`},
		{"matches", `release.version matches "^v[0-9]+"`, `(matches release.version "^v[0-9]+")`},
		{"a built-in function", `trim(repo.name) != ""`, `(!= (call trim repo.name) "")`},
		{"a function without arguments", `created < now()`, `(< created (call now))`},
		{"a Go function", `double(repo.stars) > 10`, `(> (call double repo.stars) 10)`},
		{"arithmetic", `a + 1 > b - 2`, `(> (+ a 1) (- b 2))`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := filtrs.Parse(tt.expr, filtrs.WithFunctions(double))
			if err != nil {
				t.Fatalf("Parse(%q): %v", tt.expr, err)
			}
			tree, err := f.Tree()
			if err != nil {
				t.Fatalf("Tree(): %v", err)
			}
			if got := dump(tree); got != tt.want {
				t.Errorf("Tree() of %q\n got  %s\n want %s", tt.expr, got, tt.want)
			}
		})
	}
}

func TestTreeDuration(t *testing.T) {
	tree, err := filtrs.MustParse(`age > 1h30m`).Tree()
	if err != nil {
		t.Fatal(err)
	}

	cmp, ok := tree.(*filtrs.Binary)
	if !ok {
		t.Fatalf("Tree() = %T, want *filtrs.Binary", tree)
	}
	lit, ok := cmp.Right.(*filtrs.Literal)
	if !ok || lit.Value != 90*time.Minute {
		t.Errorf("right operand = %s, want a literal of 1h30m", dump(cmp.Right))
	}
}

func TestTreeOfZeroFilter(t *testing.T) {
	var f filtrs.Filter

	tree, err := f.Tree()
	if err != nil {
		t.Fatal(err)
	}
	if got := dump(tree); got != "true" {
		t.Errorf("Tree() = %s, want true", got)
	}
}

// The properties a tree names are the ones Properties reports.
func TestTreeAgreesWithProperties(t *testing.T) {
	f := filtrs.MustParse(`repo.public && (trim(repo.name) like "git-*" || repo.stars in [1, 2]) && !repo.fork`)

	tree, err := f.Tree()
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	var walk func(filtrs.Node)
	walk = func(node filtrs.Node) {
		switch n := node.(type) {
		case *filtrs.Property:
			seen[n.Name] = true
		case *filtrs.Call:
			for _, arg := range n.Args {
				walk(arg)
			}
		case *filtrs.Binary:
			walk(n.Left)
			walk(n.Right)
		case *filtrs.Logical:
			walk(n.Left)
			walk(n.Right)
		case *filtrs.Unary:
			walk(n.Operand)
		case *filtrs.Like:
			walk(n.Operand)
		case *filtrs.Regex:
			walk(n.Operand)
		}
	}
	walk(tree)

	props := f.Properties()
	if len(props) != len(seen) {
		t.Fatalf("the tree names %d properties, Properties() %d: %v", len(seen), len(props), props)
	}
	for _, name := range props {
		if !seen[name] {
			t.Errorf("Properties() has %q, the tree doesn't", name)
		}
	}
}

func ExampleFilter_Tree() {
	tree, err := filtrs.MustParse(`repo.public && repo.stars >= 50`).Tree()
	if err != nil {
		panic(err)
	}

	and := tree.(*filtrs.Logical)
	stars := and.Right.(*filtrs.Binary)
	fmt.Println(and.Operator, stars.Left.(*filtrs.Property).Name, stars.Operator, stars.Right.(*filtrs.Literal).Value)
	// Output: && repo.stars >= 50
}
