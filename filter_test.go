package filtrs_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	filtrs "github.com/spechtlabs/filtrs-go"
)

type repo struct {
	name   string
	tags   []string
	stars  int
	public bool
	fork   bool
}

func (r repo) Get(key string) any {
	switch key {
	case "repo.name":
		return r.name
	case "repo.public":
		return r.public
	case "repo.fork":
		return r.fork
	case "repo.stars":
		return r.stars
	case "tags":
		return r.tags
	default:
		return nil
	}
}

func TestReadmeExample(t *testing.T) {
	f := filtrs.MustParse("repo.public && repo.stars >= 50")

	assertMatch(t, f, repo{name: "git-tool", public: true, stars: 87}, true)
	assertMatch(t, f, repo{name: "top-secret", public: false, stars: 3}, false)
}

func TestLanguage(t *testing.T) {
	now := time.Now()
	obj := filtrs.Map{
		"repo.name":         "Git-Tool",
		"repo.public":       true,
		"repo.fork":         false,
		"repo.stars":        uint16(87),
		"release.version":   "v1.2.3",
		"branch.name":       "feat/login",
		"asset.source-code": false,
		"tags":              []string{"backup", "Go"},
		"reviewers":         []any{"Alice", 3.0, nil},
		"title":             "  hello  ",
		"event.timestamp":   now.Add(-2 * time.Minute),
		"event.old":         now.Add(-2 * time.Hour),
		"timeout":           90 * time.Second,
		"user.password":     filtrs.Secret("hunter2"),
		"size":              int64(2048),
		"ptr":               new(int),
		"nilptr":            (*string)(nil),
		"status":            status("Active"),
	}

	for expr, want := range map[string]bool{
		`true`:                                                  true,
		`null`:                                                  false,
		`repo.public && !repo.fork`:                             true,
		`repo.name == "git-tool"`:                               true, // case-insensitive
		`repo.name contains_cs "git"`:                           false,
		`repo.name in ["git-tool", "grey"]`:                     true,
		`repo.stars > 50 && repo.stars <= 87`:                   true,
		`repo.stars + 13 == 100`:                                true,
		`"backup" in tags`:                                      true,
		`"go" in tags`:                                          true,
		`"go" in_cs tags`:                                       false,
		`"Alice" in_cs reviewers`:                               true,
		`branch.name like "feat/*"`:                             true,
		`branch.name startswith "FEAT/"`:                        true,
		`branch.name startswith_cs "FEAT/"`:                     false,
		`release.version matches r"^v\d+(\.\d+){2}$"`:           true,
		`!asset.source-code`:                                    true,
		`trim(title) == "hello"`:                                true,
		`event.timestamp > now() - 5m`:                          true,
		`event.old > ago(1h)`:                                   false,
		`event.old < datetime("2999-01-01T00:00:00")`:           true,
		`timeout > 1m && timeout < 1m30s + 1ms`:                 true,
		`user.password == "HUNTER2"`:                            true,
		`size > 1024`:                                           true,
		`ptr == 0`:                                              true,
		`nilptr == null`:                                        true,
		`status == "active"`:                                    true,
		`missing.property`:                                      false,
		`"groß" like "*ss"`:                                     true,
		`repo.name == "nope" || (repo.stars > 1 && !repo.fork)`: true,
	} {
		t.Run(expr, func(t *testing.T) {
			assertMatch(t, filtrs.MustParse(expr), obj, want)
		})
	}
}

type status string

func TestParseError(t *testing.T) {
	_, err := filtrs.Parse("repo.public & repo.fork")
	var ferr *filtrs.Error
	if !errors.As(err, &ferr) {
		t.Fatalf("Parse error = %v (%T), want *filtrs.Error", err, err)
	}
	if !strings.Contains(ferr.Message, "line 1, column 13") {
		t.Errorf("message lacks the location:\n%s", ferr.Message)
	}
	if ferr.Expr != "repo.public & repo.fork" {
		t.Errorf("Expr = %q", ferr.Expr)
	}

	for _, expr := range []string{"size >", `x matches "("`, "unknown(1)", "trim()", `"unterminated`} {
		if _, err := filtrs.Parse(expr); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", expr)
		}
	}
}

func TestLazyProperties(t *testing.T) {
	var asked []string
	obj := filtrs.FilterableFunc(func(key string) any {
		asked = append(asked, key)
		return key == "a"
	})

	assertMatch(t, filtrs.MustParse("a || b"), obj, true)
	if !slices.Equal(asked, []string{"a"}) {
		t.Errorf("looked up %v, want only [a]: || must short-circuit", asked)
	}
}

func TestProperties(t *testing.T) {
	f := filtrs.MustParse(`b.y > 1 && trim(a.x) == "" || b.y like "q*" || c matches "z"`)
	if got, want := f.Properties(), []string{"a.x", "b.y", "c"}; !slices.Equal(got, want) {
		t.Errorf("Properties() = %v, want %v", got, want)
	}
}

func TestFunctions(t *testing.T) {
	var gotArgs []any
	reverse := filtrs.NewFunction("reverse", 1, func(args []any) any {
		s, ok := args[0].(string)
		if !ok {
			return nil
		}
		r := []rune(s)
		slices.Reverse(r)
		return string(r)
	})
	echo := filtrs.NewFunction("echo", 3, func(args []any) any {
		gotArgs = args
		return args
	})

	f := filtrs.MustParse(`reverse(word) == "olleh" && echo(5m, [1, "a"], pw) contains 5m`, filtrs.WithFunctions(reverse, echo))
	assertMatch(t, f, filtrs.Map{"word": "hello", "pw": filtrs.Secret("s3cret")}, true)

	want := []any{5 * time.Minute, []any{1.0, "a"}, filtrs.Secret("s3cret")}
	if fmt.Sprintf("%#v", gotArgs) != fmt.Sprintf("%#v", want) || gotArgs[2].(filtrs.Secret) != "s3cret" {
		t.Errorf("echo got %#v, want %#v", gotArgs, want)
	}

	if _, err := filtrs.Parse(`reverse(a, b)`, filtrs.WithFunctions(reverse)); err == nil {
		t.Error("wrong arity parsed, want an error")
	}
	if _, err := filtrs.Parse(`reverse(a)`); err == nil {
		t.Error("function parsed without WithFunctions, want an error")
	}
}

func TestDateTimeRoundTrip(t *testing.T) {
	ts := time.Date(2026, 3, 12, 12, 0, 0, 123456789, time.FixedZone("CET", 3600))
	var got any
	id := filtrs.NewFunction("id", 1, func(args []any) any { got = args[0]; return args[0] })

	f := filtrs.MustParse(`id(t) == datetime("2026-03-12T11:00:00.123456789")`, filtrs.WithFunctions(id))
	assertMatch(t, f, filtrs.Map{"t": ts}, true)
	if gt, ok := got.(time.Time); !ok || !gt.Equal(ts) {
		t.Errorf("round-tripped %v, want %v", got, ts)
	}
}

func TestUnsupportedValue(t *testing.T) {
	_, err := filtrs.MustParse("x").Matches(filtrs.Map{"x": map[string]int{}})
	if !errors.Is(err, filtrs.ErrUnsupportedValue) {
		t.Fatalf("err = %v, want ErrUnsupportedValue", err)
	}
	if !strings.Contains(err.Error(), `"x"`) {
		t.Errorf("error doesn't name the property: %v", err)
	}
}

func TestPanicPropagates(t *testing.T) {
	f := filtrs.MustParse("x")
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("recovered %v, want boom", r)
			}
		}()
		_, _ = f.Matches(filtrs.FilterableFunc(func(string) any { panic("boom") }))
		t.Error("Matches returned, want a panic")
	}()

	// The instance that served the panicking call still works.
	for range runtime.GOMAXPROCS(0) * 2 {
		assertMatch(t, f, filtrs.Map{"x": true}, true)
	}
}

func TestZeroFilterMatchesEverything(t *testing.T) {
	var f filtrs.Filter
	assertMatch(t, &f, nil, true)
	if f.String() != "true" {
		t.Errorf("String() = %q", f.String())
	}
}

func TestJSON(t *testing.T) {
	var cfg struct {
		Filter   filtrs.Filter  `json:"filter"`
		Optional filtrs.Filter  `json:"optional"`
		Ptr      *filtrs.Filter `json:"ptr"`
	}
	if err := json.Unmarshal([]byte(`{"filter": "stars > 10", "optional": null, "ptr": "true"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	assertMatch(t, &cfg.Filter, filtrs.Map{"stars": 11}, true)
	assertMatch(t, &cfg.Optional, filtrs.Map{}, true)

	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"filter\":\"stars \\u003e 10\",\"optional\":\"true\",\"ptr\":\"true\"}"; string(out) != want {
		t.Errorf("Marshal = %q", out)
	}

	if err := json.Unmarshal([]byte(`{"filter": "&&"}`), &cfg); err == nil {
		t.Error("invalid filter unmarshaled, want an error")
	}
}

func TestSecretNeverPrints(t *testing.T) {
	s := filtrs.Secret("hunter2")
	for _, got := range []string{fmt.Sprint(s), fmt.Sprintf("%v %s %q %#v %x", s, s, s, s, s), s.String()} {
		if strings.Contains(got, "hunter2") {
			t.Errorf("secret leaked: %s", got)
		}
	}
}

func TestConcurrentAndCollected(t *testing.T) {
	var wg sync.WaitGroup
	for g := range 32 {
		wg.Go(func() {
			for i := range 200 {
				f := filtrs.MustParse(fmt.Sprintf("n == %d && name like \"g%d-*\"", i, g))
				assertMatch(t, f, filtrs.Map{"n": i, "name": fmt.Sprintf("G%d-x", g)}, true)
				assertMatch(t, f, filtrs.Map{"n": i + 1}, false)
			}
		})
	}
	wg.Wait()
	runtime.GC()
	runtime.GC()

	assertMatch(t, filtrs.MustParse("true"), nil, true)
}

// The release workflow tags this module with the filt-rs version in
// shim/Cargo.lock, so the embedded wasm must be built from exactly that.
func TestUpstreamVersionMatchesCargoLock(t *testing.T) {
	lock, err := os.ReadFile("shim/Cargo.lock")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^name = "filt-rs"\nversion = "([^"]+)"`).FindSubmatch(lock)
	if m == nil {
		t.Fatal("shim/Cargo.lock has no filt-rs package")
	}
	if got, want := filtrs.UpstreamVersion(), string(m[1]); got != want {
		t.Errorf("UpstreamVersion() = %q, but shim/Cargo.lock has filt-rs %q: run 'mise run wasm'", got, want)
	}
}

func assertMatch(t *testing.T, f *filtrs.Filter, obj filtrs.Filterable, want bool) {
	t.Helper()
	got, err := f.Matches(obj)
	if err != nil {
		t.Fatalf("%s: Matches: %v", f, err)
	}
	if got != want {
		t.Errorf("%s: Matches = %v, want %v", f, got, want)
	}
}

func BenchmarkMatches(b *testing.B) {
	f := filtrs.MustParse(`repo.public && !repo.fork && repo.name in ["git-tool", "grey"] && repo.stars >= 50`)
	r := repo{name: "grey", public: true, stars: 87}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if ok, err := f.Matches(r); !ok || err != nil {
				b.Fatal(ok, err)
			}
		}
	})
}

func ExampleParse() {
	filter, err := filtrs.Parse(`repo.public && repo.stars >= 50`)
	if err != nil {
		panic(err)
	}

	ok, _ := filter.Matches(filtrs.Map{"repo.public": true, "repo.stars": 87})
	fmt.Println(ok)
	// Output: true
}
