# filtrs-go

[filt-rs](https://github.com/SierraSoftworks/filters) for Go.

filt-rs is a small filter expression language from Sierra Softworks. Your
users write filters like this one, and your program matches its objects
against them:

```text
repo.public && !repo.fork && repo.name in ["git-tool", "grey"]
```

This package doesn't re-implement the language. It embeds filt-rs itself,
compiled to WebAssembly, and runs it on [wazero](https://wazero.io), a
WebAssembly runtime written in Go. There is no cgo and no shared library, and
it builds for every platform Go does. A filter parses, matches and fails in Go
exactly as it does in Rust, down to the wording of the error messages.

Each release of filtrs-go has the same version as the filt-rs release it
embeds. v1.1.3 is filt-rs 1.1.3.

## Install

```shell
go get github.com/spechtlabs/filtrs-go
```

## Usage

Implement `Filterable` to expose your objects' properties, then parse a filter
once and match as many objects against it as you like:

```go
package main

import (
	"fmt"

	filtrs "github.com/spechtlabs/filtrs-go"
)

type Repo struct {
	Name   string
	Public bool
	Stars  int
}

func (r Repo) Get(key string) any {
	switch key {
	case "repo.name":
		return r.Name
	case "repo.public":
		return r.Public
	case "repo.stars":
		return r.Stars
	default:
		return nil // unknown properties are null
	}
}

func main() {
	filter, err := filtrs.Parse("repo.public && repo.stars >= 50")
	if err != nil {
		panic(err)
	}

	ok, err := filter.Matches(Repo{Name: "git-tool", Public: true, Stars: 87})
	fmt.Println(ok, err) // true <nil>
}
```

For an object that is already a bag of values, `filtrs.Map` is a
`Filterable`, and `filtrs.FilterableFunc` turns a function into one:

```go
filter.Matches(filtrs.Map{"repo.public": true, "repo.stars": 87})
```

The language itself (operators, `like` and `matches` patterns, case
sensitivity, durations, `now()` and the other built-in functions) is
documented in [filt-rs's README](https://github.com/SierraSoftworks/filters#filter-syntax).
Every optional filt-rs feature is compiled in, so `matches`, datetimes,
durations and secrets all work.

### Values

`Get` returns plain Go values, which map to the language's types like this:

| Go                                                  | filt-rs                                |
| --------------------------------------------------- | -------------------------------------- |
| `nil`, or a nil pointer                             | `null`                                 |
| `bool`                                              | boolean                                |
| any integer or float type                           | number (a float64, as in filt-rs)      |
| `string`                                            | string                                 |
| `filtrs.Secret`                                     | secret (compares like a string)        |
| `time.Time`                                         | datetime                               |
| `time.Duration`                                     | duration                               |
| a slice or array of the above                       | tuple                                  |
| a named type over one of these (`type Status string`) | the underlying type                  |
| a type implementing `filtrs.Valuer`                 | whatever its `FilterValue()` returns   |

A map, struct or other type has no counterpart, and `Matches` returns an
error wrapping `filtrs.ErrUnsupportedValue`.

`filtrs.Secret` behaves like a string in a filter but prints `[REDACTED]`
whatever verb you format it with. Like filt-rs's secrets, it doesn't compare
in constant time.

### Errors

A filter that doesn't parse returns a `*filtrs.Error`. Its message is filt-rs's
own, written for the person who typed the filter:

```text
Oops! Filter included an orphaned '&' at line 1, column 13 which is not a valid operator.

To try and fix this, you can:
 - Ensure that you are using the '&&' operator to implement a logical AND within your filter.
```

### Lazy properties

`Matches` calls `Get` only for the properties evaluation reaches, so `a || b`
never asks for `b` when `a` is true. To learn up front which properties a
filter uses, call `Properties()`:

```go
filtrs.MustParse(`repo.stars > 10 && trim(repo.name) != ""`).Properties()
// [repo.name repo.stars]
```

### The parsed tree

`Matches` needs the object in memory. When the objects live in a database,
you can translate the filter into a query instead. `Tree()` returns the
filter as filt-rs parsed it, with precedence and parentheses resolved:

```go
tree, err := filtrs.MustParse(`repo.public && repo.stars >= 50`).Tree()

and := tree.(*filtrs.Logical)   // and.Operator == filtrs.OpAnd
stars := and.Right.(*filtrs.Binary)
stars.Left.(*filtrs.Property).Name // "repo.stars"
stars.Operator                     // filtrs.OpGreaterEqual
stars.Right.(*filtrs.Literal).Value // float64(50)
```

A node is a `*Literal`, `*Property`, `*Call`, `*Binary`, `*Logical`,
`*Unary`, `*Like` or `*Regex`. The translation is yours to get right:
filt-rs compares strings without regard to case unless the operator ends in
`_cs`, treats a missing property as null, and calls null, false, 0, `""` and
an empty tuple falsy. Refuse what your target language can't express, such as
a function it doesn't have.

### Your own functions

Functions written in Go work the same way as filt-rs's `Function` trait. They
have a name and a fixed arity, and filt-rs rejects a call with the wrong
number of arguments at parse time:

```go
reverse := filtrs.NewFunction("reverse", 1, func(args []any) any {
	s, ok := args[0].(string)
	if !ok {
		return nil
	}
	r := []rune(s)
	slices.Reverse(r)
	return string(r)
})

filter, err := filtrs.Parse(`reverse(word) == "olleh"`, filtrs.WithFunctions(reverse))
```

Arguments arrive as `nil`, `bool`, `float64`, `string`, `filtrs.Secret`,
`time.Time`, `time.Duration` or `[]any`. On a name collision the built-in
function wins, as it does in filt-rs.

### Configuration files

`Filter` implements `encoding.TextMarshaler` and `TextUnmarshaler`, so a
filter decodes straight out of JSON, YAML or TOML. The zero `Filter` matches
everything, so a missing or `null` field needs no special case. This is how
filt-rs's serde support behaves too.

```go
type BackupPolicy struct {
	Kind   string        `json:"kind"`
	Filter filtrs.Filter `json:"filter"`
}
```

## Performance

Matching a four-clause filter against a struct takes about 0.8 µs on an Apple
M5 Pro, with all cores busy (`go test -bench .`). Each match crosses into
WebAssembly once, plus once more for every property it reads.

A `*Filter` is safe for concurrent use. Calls run on a pool of WebAssembly
instances, at most `GOMAXPROCS` of them. Each instance parses a filter the
first time it evaluates it. The first `Parse` or `Matches` in a process
compiles the module, which took about 170 ms on the same machine. When the garbage
collector reclaims a `Filter`, every instance frees its copy.

## How it works

```text
shim/          a Rust crate that depends on filt-rs from crates.io and exports
               a small C ABI: parse, match, list properties, export the tree
filtrs.wasm    shim/ built for wasm32-wasip1, committed, and embedded with go:embed
*.go           runs filtrs.wasm on wazero and answers filt-rs's property
               lookups and function calls from Go
```

`filtrs.UpstreamVersion()` returns the filt-rs version embedded in the binary.

## Versioning

The module's version is always the version of the filt-rs it embeds, which
`shim/Cargo.lock` names. Three workflows keep the two in step:

1. `update-filt-rs.yaml` checks crates.io every day. When filt-rs has a new
   release, it updates `shim/`, rebuilds `filtrs.wasm` and opens a pull
   request that merges itself once CI passes.
2. CI rebuilds `filtrs.wasm` from `shim/` and fails if the committed file
   differs, and a test checks that the embedded module reports the version
   `Cargo.lock` names.
3. `release.yaml` runs on every push to `main`. If no tag exists for the
   filt-rs version in `Cargo.lock`, it tags `v<version>` and writes the
   GitHub release.

So Go-side fixes and dependency updates merged to `main` ship with the next
filt-rs release, not on their own. A new filt-rs major version isn't picked
up automatically. Go needs the module path to end in `/v2` first, so the
update workflow opens an issue instead.

## Development

The toolchain (Go, Rust with the `wasm32-wasip1` target, and the linters) is
pinned in `.mise.toml`:

```shell
mise install
mise run check            # everything CI runs
mise run test             # Go tests, with -race
mise run wasm             # rebuild filtrs.wasm after changing shim/
mise run update-filt-rs   # what the daily workflow does
```

The committed `filtrs.wasm` is the Linux x86_64 build that CI makes. The
build is byte-for-byte reproducible on the same kind of host, but cargo hashes
the host triple into symbol names, so a Mac produces a module that works the
same but has different bytes. After changing `shim/`, push your branch, let
CI's Wasm job fail, then run `mise run wasm-from-ci` to fetch its build and
commit that.

## License

filtrs-go is licensed under the [MIT License](LICENSE), like filt-rs. filt-rs
and the other crates compiled into `filtrs.wasm` keep their own licenses (MIT
and/or Apache-2.0); see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
