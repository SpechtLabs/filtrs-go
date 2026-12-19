//! A thin WebAssembly ABI over [filt-rs](https://crates.io/crates/filt-rs).
//!
//! The Go package in the repository root embeds the module this crate builds
//! (`filtrs.wasm`) and drives it with wazero. Nothing here re-implements the
//! language: parsing, evaluation and error messages all come from filt-rs.
//!
//! # ABI
//!
//! Every pointer and length is a 32-bit wasm address. Strings are UTF-8.
//!
//! Exports, called by Go:
//!
//! - `filtrs_alloc(len) -> ptr` / `filtrs_free(ptr, len)`: guest memory for
//!   Go to write arguments into.
//! - `filtrs_parse(src, src_len, fns, fns_len) -> handle`: parses a filter.
//!   `fns` lists the Go functions the filter may call (see
//!   [`decode_functions`]). Returns a handle `>= 0`, or `-1` with the error
//!   message in the output buffer.
//! - `filtrs_matches(handle) -> 0 | 1 | -1`: evaluates a filter against the
//!   Go object whose properties the `get` import returns.
//! - `filtrs_properties(handle) -> count`: writes the distinct property names
//!   the filter references to the output buffer, as a list of strings.
//! - `filtrs_tree(handle) -> len`: writes the filter's expression tree to the
//!   output buffer, in the encoding [`Tree`] documents.
//! - `filtrs_drop(handle)`: frees a parsed filter.
//! - `filtrs_version() -> len`: writes the filt-rs version to the output buffer.
//! - `filtrs_out_ptr()` / `filtrs_out_len()`: the output buffer.
//!
//! Imports, module `filtrs`, provided by Go:
//!
//! - `get(key, key_len) -> len`: encodes the value of a property of the object
//!   being matched and returns its length.
//! - `call(fn_id, args, args_len) -> len`: calls Go function `fn_id` with the
//!   encoded arguments, and returns the length of its encoded result.
//! - `take(dst)`: copies the bytes the last `get` or `call` produced to `dst`.
//!
//! Values cross the boundary in the encoding [`encode`] and [`decode`] share.

use std::borrow::Cow;
use std::cell::RefCell;
use std::collections::BTreeSet;
use std::sync::Arc;

use filt_rs::{
    BinaryOperator, CompiledRegex, Expr, ExprVisitor, Filter, FilterValue, Filterable, Function,
    Glob, LogicalOperator, UnaryOperator,
};
use secrecy::ExposeSecret;

#[link(wasm_import_module = "filtrs")]
unsafe extern "C" {
    fn get(key: *const u8, key_len: usize) -> usize;
    fn call(id: u32, args: *const u8, args_len: usize) -> usize;
    fn take(dst: *mut u8);
}

thread_local! {
    static FILTERS: RefCell<Vec<Option<Filter>>> = const { RefCell::new(Vec::new()) };
    static OUT: RefCell<Vec<u8>> = const { RefCell::new(Vec::new()) };
}

fn set_out(bytes: Vec<u8>) {
    OUT.with(|out| *out.borrow_mut() = bytes);
}

fn fail(message: impl Into<String>) -> i32 {
    set_out(message.into().into_bytes());
    -1
}

/// Reads the bytes the host staged with its last `get` or `call`.
fn take_staged(len: usize) -> Vec<u8> {
    let mut buf = vec![0u8; len];
    if len > 0 {
        unsafe { take(buf.as_mut_ptr()) };
    }
    buf
}

unsafe fn slice<'a>(ptr: *const u8, len: usize) -> &'a [u8] {
    if len == 0 {
        &[]
    } else {
        unsafe { std::slice::from_raw_parts(ptr, len) }
    }
}

// ---------------------------------------------------------------------------
// Value encoding
//
// One tag byte, then the payload, little-endian:
//
//   0 null
//   1 bool      u8
//   2 number    f64
//   3 string    u32 length, bytes
//   4 tuple     u32 count, values
//   5 secret    u32 length, bytes
//   6 datetime  i64 seconds since the Unix epoch, u32 nanoseconds
//   7 duration  i64 nanoseconds (saturating)
// ---------------------------------------------------------------------------

const TAG_NULL: u8 = 0;
const TAG_BOOL: u8 = 1;
const TAG_NUMBER: u8 = 2;
const TAG_STRING: u8 = 3;
const TAG_TUPLE: u8 = 4;
const TAG_SECRET: u8 = 5;
const TAG_DATETIME: u8 = 6;
const TAG_DURATION: u8 = 7;

fn put_str(out: &mut Vec<u8>, s: &str) {
    out.extend_from_slice(&(s.len() as u32).to_le_bytes());
    out.extend_from_slice(s.as_bytes());
}

fn encode(value: &FilterValue<'_>, out: &mut Vec<u8>) {
    match value {
        FilterValue::Null => out.push(TAG_NULL),
        FilterValue::Bool(b) => {
            out.push(TAG_BOOL);
            out.push(*b as u8);
        }
        FilterValue::Number(n) => {
            out.push(TAG_NUMBER);
            out.extend_from_slice(&n.to_le_bytes());
        }
        FilterValue::String(s) => {
            out.push(TAG_STRING);
            put_str(out, s);
        }
        FilterValue::Tuple(items) => {
            out.push(TAG_TUPLE);
            out.extend_from_slice(&(items.len() as u32).to_le_bytes());
            for item in items {
                encode(item, out);
            }
        }
        FilterValue::Secret(s) => {
            out.push(TAG_SECRET);
            put_str(out, s.expose_secret());
        }
        FilterValue::DateTime(t) => {
            out.push(TAG_DATETIME);
            out.extend_from_slice(&t.timestamp().to_le_bytes());
            out.extend_from_slice(&t.timestamp_subsec_nanos().to_le_bytes());
        }
        FilterValue::Duration(d) => {
            out.push(TAG_DURATION);
            let nanos = d
                .num_nanoseconds()
                .unwrap_or(if *d < chrono::Duration::zero() {
                    i64::MIN
                } else {
                    i64::MAX
                });
            out.extend_from_slice(&nanos.to_le_bytes());
        }
    }
}

struct Reader<'a> {
    buf: &'a [u8],
}

impl<'a> Reader<'a> {
    fn bytes(&mut self, n: usize) -> Option<&'a [u8]> {
        if self.buf.len() < n {
            return None;
        }
        let (head, tail) = self.buf.split_at(n);
        self.buf = tail;
        Some(head)
    }

    fn u8(&mut self) -> Option<u8> {
        self.bytes(1).map(|b| b[0])
    }

    fn u32(&mut self) -> Option<u32> {
        self.bytes(4)
            .map(|b| u32::from_le_bytes(b.try_into().unwrap()))
    }

    fn i64(&mut self) -> Option<i64> {
        self.bytes(8)
            .map(|b| i64::from_le_bytes(b.try_into().unwrap()))
    }

    fn f64(&mut self) -> Option<f64> {
        self.bytes(8)
            .map(|b| f64::from_le_bytes(b.try_into().unwrap()))
    }

    fn string(&mut self) -> Option<&'a str> {
        let len = self.u32()? as usize;
        std::str::from_utf8(self.bytes(len)?).ok()
    }

    fn value(&mut self) -> Option<FilterValue<'static>> {
        Some(match self.u8()? {
            TAG_NULL => FilterValue::Null,
            TAG_BOOL => FilterValue::Bool(self.u8()? != 0),
            TAG_NUMBER => FilterValue::Number(self.f64()?),
            TAG_STRING => FilterValue::String(Cow::Owned(self.string()?.to_owned())),
            TAG_TUPLE => {
                let count = self.u32()? as usize;
                // Every value takes at least one byte, so a count larger than
                // what is left is malformed; don't let it drive the allocation.
                let mut items = Vec::with_capacity(count.min(self.buf.len()));
                for _ in 0..count {
                    items.push(self.value()?);
                }
                FilterValue::Tuple(items)
            }
            TAG_SECRET => FilterValue::secret(self.string()?),
            TAG_DATETIME => {
                let secs = self.i64()?;
                let nanos = self.u32()?;
                FilterValue::DateTime(chrono::DateTime::from_timestamp(secs, nanos)?)
            }
            TAG_DURATION => FilterValue::Duration(chrono::Duration::nanoseconds(self.i64()?)),
            _ => return None,
        })
    }
}

/// Decodes one value; anything malformed reads as null, which is what filt-rs
/// itself does with a value it can't use.
fn decode(buf: &[u8]) -> FilterValue<'static> {
    Reader { buf }.value().unwrap_or(FilterValue::Null)
}

// ---------------------------------------------------------------------------
// The Go side: the object being matched, and functions written in Go.
// ---------------------------------------------------------------------------

/// The object being matched lives in Go; every property lookup asks for it.
struct HostObject;

impl Filterable for HostObject {
    fn get(&self, key: &str) -> FilterValue<'_> {
        let len = unsafe { get(key.as_ptr(), key.len()) };
        decode(&take_staged(len))
    }
}

/// A function written in Go, made available to filters by name.
struct HostFunction {
    id: u32,
    name: String,
    arity: usize,
}

impl Function for HostFunction {
    fn name(&self) -> &str {
        &self.name
    }

    fn arity(&self) -> usize {
        self.arity
    }

    fn call<'a>(&self, args: &[Cow<'a, FilterValue<'a>>]) -> Cow<'a, FilterValue<'a>> {
        let mut buf = Vec::new();
        buf.extend_from_slice(&(args.len() as u32).to_le_bytes());
        for arg in args {
            encode(arg, &mut buf);
        }
        let len = unsafe { call(self.id, buf.as_ptr(), buf.len()) };
        Cow::Owned(decode(&take_staged(len)))
    }
}

/// Reads the function list `filtrs_parse` takes: a u32 count, then for each
/// function its u32 arity and its name as a string. A function's id is its
/// index in the list.
fn decode_functions(buf: &[u8]) -> Option<Vec<Arc<dyn Function>>> {
    let mut r = Reader { buf };
    if r.buf.is_empty() {
        return Some(Vec::new());
    }
    let count = r.u32()?;
    let mut fns: Vec<Arc<dyn Function>> = Vec::with_capacity((count as usize).min(r.buf.len()));
    for id in 0..count {
        let arity = r.u32()? as usize;
        let name = r.string()?.to_owned();
        fns.push(Arc::new(HostFunction { id, name, arity }));
    }
    Some(fns)
}

// ---------------------------------------------------------------------------
// Property collection
// ---------------------------------------------------------------------------

#[derive(Default)]
struct Properties<'a> {
    names: BTreeSet<&'a str>,
}

impl<'a> ExprVisitor<'a, ()> for Properties<'a> {
    fn visit_literal(&mut self, _value: &'a FilterValue<'a>) {}

    fn visit_property(&mut self, name: &'a str) {
        self.names.insert(name);
    }

    fn visit_function_call(&mut self, _function: &'a dyn Function, args: &'a [Expr<'a>]) {
        for arg in args {
            self.visit_expr(arg);
        }
    }

    fn visit_binary(&mut self, left: &'a Expr<'a>, _op: BinaryOperator, right: &'a Expr<'a>) {
        self.visit_expr(left);
        self.visit_expr(right);
    }

    fn visit_logical(&mut self, left: &'a Expr<'a>, _op: LogicalOperator, right: &'a Expr<'a>) {
        self.visit_expr(left);
        self.visit_expr(right);
    }

    fn visit_unary(&mut self, _op: UnaryOperator, right: &'a Expr<'a>) {
        self.visit_expr(right);
    }

    fn visit_like(&mut self, left: &'a Expr<'a>, _glob: &'a Glob) {
        self.visit_expr(left);
    }

    fn visit_matches(&mut self, left: &'a Expr<'a>, _regex: &'a CompiledRegex) {
        self.visit_expr(left);
    }
}

// ---------------------------------------------------------------------------
// The expression tree
//
// One tag byte per node, then its payload. Strings are a u32 length and
// bytes, as in the value encoding. Operators travel as the symbol filt-rs
// writes them with (`==`, `contains`, `&&`), so a new operator needs no
// change here.
//
//   0 literal   value
//   1 property  string name
//   2 call      string name, u32 count, nodes
//   3 binary    string operator, left node, right node
//   4 logical   string operator, left node, right node
//   5 unary     string operator, node
//   6 like      u8 case-sensitive, string pattern, node
//   7 matches   string pattern, node
// ---------------------------------------------------------------------------

const NODE_LITERAL: u8 = 0;
const NODE_PROPERTY: u8 = 1;
const NODE_CALL: u8 = 2;
const NODE_BINARY: u8 = 3;
const NODE_LOGICAL: u8 = 4;
const NODE_UNARY: u8 = 5;
const NODE_LIKE: u8 = 6;
const NODE_MATCHES: u8 = 7;

#[derive(Default)]
struct Tree {
    out: Vec<u8>,
}

impl<'a> ExprVisitor<'a, ()> for Tree {
    fn visit_literal(&mut self, value: &'a FilterValue<'a>) {
        self.out.push(NODE_LITERAL);
        encode(value, &mut self.out);
    }

    fn visit_property(&mut self, name: &'a str) {
        self.out.push(NODE_PROPERTY);
        put_str(&mut self.out, name);
    }

    fn visit_function_call(&mut self, function: &'a dyn Function, args: &'a [Expr<'a>]) {
        self.out.push(NODE_CALL);
        put_str(&mut self.out, function.name());
        self.out
            .extend_from_slice(&(args.len() as u32).to_le_bytes());
        for arg in args {
            self.visit_expr(arg);
        }
    }

    fn visit_binary(&mut self, left: &'a Expr<'a>, op: BinaryOperator, right: &'a Expr<'a>) {
        self.out.push(NODE_BINARY);
        put_str(&mut self.out, op.symbol());
        self.visit_expr(left);
        self.visit_expr(right);
    }

    fn visit_logical(&mut self, left: &'a Expr<'a>, op: LogicalOperator, right: &'a Expr<'a>) {
        self.out.push(NODE_LOGICAL);
        put_str(&mut self.out, op.symbol());
        self.visit_expr(left);
        self.visit_expr(right);
    }

    fn visit_unary(&mut self, op: UnaryOperator, right: &'a Expr<'a>) {
        self.out.push(NODE_UNARY);
        put_str(&mut self.out, op.symbol());
        self.visit_expr(right);
    }

    fn visit_like(&mut self, left: &'a Expr<'a>, glob: &'a Glob) {
        self.out.push(NODE_LIKE);
        self.out.push(glob.is_case_sensitive() as u8);
        put_str(&mut self.out, glob.pattern());
        self.visit_expr(left);
    }

    fn visit_matches(&mut self, left: &'a Expr<'a>, regex: &'a CompiledRegex) {
        self.out.push(NODE_MATCHES);
        put_str(&mut self.out, regex.pattern());
        self.visit_expr(left);
    }
}

// ---------------------------------------------------------------------------
// Exports
// ---------------------------------------------------------------------------

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_alloc(len: usize) -> *mut u8 {
    let mut buf = Vec::<u8>::with_capacity(len);
    let ptr = buf.as_mut_ptr();
    std::mem::forget(buf);
    ptr
}

/// # Safety
///
/// `ptr` and `len` must come from one earlier `filtrs_alloc` call.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn filtrs_free(ptr: *mut u8, len: usize) {
    drop(unsafe { Vec::from_raw_parts(ptr, 0, len) });
}

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_out_ptr() -> *const u8 {
    OUT.with(|out| out.borrow().as_ptr())
}

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_out_len() -> usize {
    OUT.with(|out| out.borrow().len())
}

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_version() -> usize {
    let version = env!("FILTRS_UPSTREAM_VERSION");
    set_out(version.as_bytes().to_vec());
    version.len()
}

/// # Safety
///
/// Both buffers must be readable for their lengths.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn filtrs_parse(
    src: *const u8,
    src_len: usize,
    fns: *const u8,
    fns_len: usize,
) -> i32 {
    let Ok(src) = std::str::from_utf8(unsafe { slice(src, src_len) }) else {
        return fail("The filter expression is not valid UTF-8.");
    };
    let Some(functions) = decode_functions(unsafe { slice(fns, fns_len) }) else {
        return fail("The function list passed to the filter parser is malformed.");
    };

    let filter = match Filter::with_functions(src, functions) {
        Ok(filter) => filter,
        Err(err) => return fail(err.to_string()),
    };

    FILTERS.with(|filters| {
        let mut filters = filters.borrow_mut();
        let slot = filters.iter().position(Option::is_none).unwrap_or_else(|| {
            filters.push(None);
            filters.len() - 1
        });
        filters[slot] = Some(filter);
        slot as i32
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_matches(handle: u32) -> i32 {
    FILTERS.with(|filters| {
        let filters = filters.borrow();
        let Some(Some(filter)) = filters.get(handle as usize) else {
            return fail(format!("No parsed filter has the handle {handle}."));
        };
        match filter.matches(&HostObject) {
            Ok(matched) => matched as i32,
            Err(err) => fail(err.to_string()),
        }
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_properties(handle: u32) -> i32 {
    FILTERS.with(|filters| {
        let filters = filters.borrow();
        let Some(Some(filter)) = filters.get(handle as usize) else {
            return fail(format!("No parsed filter has the handle {handle}."));
        };
        let mut props = Properties::default();
        filter.visit(&mut props);

        let mut out = Vec::new();
        out.extend_from_slice(&(props.names.len() as u32).to_le_bytes());
        for name in &props.names {
            put_str(&mut out, name);
        }
        set_out(out);
        props.names.len() as i32
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_tree(handle: u32) -> i32 {
    FILTERS.with(|filters| {
        let filters = filters.borrow();
        let Some(Some(filter)) = filters.get(handle as usize) else {
            return fail(format!("No parsed filter has the handle {handle}."));
        };
        let mut tree = Tree::default();
        filter.visit(&mut tree);

        let len = tree.out.len() as i32;
        set_out(tree.out);
        len
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn filtrs_drop(handle: u32) {
    FILTERS.with(|filters| {
        if let Some(slot) = filters.borrow_mut().get_mut(handle as usize) {
            *slot = None;
        }
    });
}
