package filtrs

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// filtrsWasm is filt-rs, compiled to WebAssembly by the shim crate in shim/.
// `mise run wasm` rebuilds it.
//
//go:embed filtrs.wasm
var filtrsWasm []byte

// defaultEngine compiles the module on first use, once per process.
var defaultEngine = sync.OnceValues(func() (*engine, error) {
	return newEngine(context.Background())
})

// nextFilterID numbers parsed filters; 0 is the zero Filter, which matches
// everything.
var nextFilterID atomic.Uint64

// engine owns the wazero runtime and a pool of module instances. A wasm
// instance runs one call at a time, so concurrent Matches calls each take an
// instance of their own, up to GOMAXPROCS of them.
type engine struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule

	live map[*instance]struct{} // guarded by mu

	// slots caps the number of instances in use at once.
	slots chan struct{}

	idle []*instance // guarded by mu
	mu   sync.Mutex
}

func newEngine(ctx context.Context) (*engine, error) {
	rt := wazero.NewRuntime(ctx)

	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("filtrs: instantiating WASI: %w", err)
	}

	i32 := api.ValueTypeI32
	_, err := rt.NewHostModuleBuilder("filtrs").
		NewFunctionBuilder().
		WithGoModuleFunction(api.GoModuleFunc(hostGet), []api.ValueType{i32, i32}, []api.ValueType{i32}).
		Export("get").
		NewFunctionBuilder().
		WithGoModuleFunction(api.GoModuleFunc(hostCall), []api.ValueType{i32, i32, i32}, []api.ValueType{i32}).
		Export("call").
		NewFunctionBuilder().
		WithGoModuleFunction(api.GoModuleFunc(hostTake), []api.ValueType{i32}, nil).
		Export("take").
		Instantiate(ctx)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("filtrs: instantiating host module: %w", err)
	}

	compiled, err := rt.CompileModule(ctx, filtrsWasm)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("filtrs: compiling filt-rs: %w", err)
	}

	return &engine{
		rt:       rt,
		compiled: compiled,
		slots:    make(chan struct{}, runtime.GOMAXPROCS(0)),
		live:     make(map[*instance]struct{}),
	}, nil
}

// acquire hands out an idle instance, or a new one while fewer than
// GOMAXPROCS exist, and blocks otherwise.
func (e *engine) acquire(ctx context.Context) (*instance, error) {
	e.slots <- struct{}{}

	e.mu.Lock()
	var inst *instance
	if n := len(e.idle); n > 0 {
		inst = e.idle[n-1]
		e.idle = e.idle[:n-1]
	}
	var dropped []uint64
	if inst != nil {
		dropped, inst.dropped = inst.dropped, nil
	}
	e.mu.Unlock()

	if inst == nil {
		var err error
		if inst, err = e.newInstance(ctx); err != nil {
			<-e.slots
			return nil, err
		}
		e.mu.Lock()
		e.live[inst] = struct{}{}
		e.mu.Unlock()
	}

	for _, id := range dropped {
		inst.forget(ctx, id)
	}
	return inst, nil
}

// release returns an instance to the pool. One whose last call trapped may
// hold half-updated state, so it is closed instead.
func (e *engine) release(ctx context.Context, inst *instance) {
	e.mu.Lock()
	if inst.broken {
		delete(e.live, inst)
	} else {
		e.idle = append(e.idle, inst)
	}
	e.mu.Unlock()

	if inst.broken {
		_ = inst.mod.Close(ctx)
	}
	<-e.slots
}

// forget queues a garbage-collected filter to be freed by every instance.
// Only an instance's holder may touch its handles, so each one frees the
// filter (if it ever parsed it) when it is next acquired.
func (e *engine) forget(id uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for inst := range e.live {
		inst.dropped = append(inst.dropped, id)
	}
}

// with runs fn on a pooled instance.
func (e *engine) with(ctx context.Context, fn func(context.Context, *instance) error) error {
	inst, err := e.acquire(ctx)
	if err != nil {
		return err
	}
	defer e.release(ctx, inst)
	return fn(context.WithValue(ctx, instanceKey{}, inst), inst)
}

type instanceKey struct{}

// errGuestMemory means the guest handed out an address outside its memory,
// which only a broken module does.
var errGuestMemory = errors.New("filtrs: wasm memory access out of range")

// instance is one instantiation of the filt-rs module, with its own memory and
// its own parsed copy of every filter it has evaluated.
type instance struct {
	mod    api.Module
	stderr *bytes.Buffer

	alloc, free, parse, matches, properties, tree, drop, outPtr, outLen, version api.Function

	// handles maps a filter's ID to its handle in this instance.
	handles map[uint64]uint32
	// dropped lists garbage-collected filters to free; guarded by engine.mu.
	dropped []uint64

	// call is the Matches call in progress, which the host functions serve.
	call *matchCall
	// staged holds the bytes the guest collects with take.
	staged []byte

	broken bool
}

func (e *engine) newInstance(ctx context.Context) (*instance, error) {
	stderr := new(bytes.Buffer)
	cfg := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithSysWalltime().
		WithSysNanotime().
		WithRandSource(rand.Reader).
		WithStderr(stderr)

	mod, err := e.rt.InstantiateModule(ctx, e.compiled, cfg)
	if err != nil {
		return nil, fmt.Errorf("filtrs: instantiating filt-rs: %w", err)
	}

	inst := &instance{mod: mod, stderr: stderr, handles: make(map[uint64]uint32)}
	for name, fn := range map[string]*api.Function{
		"filtrs_alloc":      &inst.alloc,
		"filtrs_free":       &inst.free,
		"filtrs_parse":      &inst.parse,
		"filtrs_matches":    &inst.matches,
		"filtrs_properties": &inst.properties,
		"filtrs_tree":       &inst.tree,
		"filtrs_drop":       &inst.drop,
		"filtrs_out_ptr":    &inst.outPtr,
		"filtrs_out_len":    &inst.outLen,
		"filtrs_version":    &inst.version,
	} {
		if *fn = mod.ExportedFunction(name); *fn == nil {
			_ = mod.Close(ctx)
			return nil, fmt.Errorf("filtrs: the embedded module does not export %s", name)
		}
	}
	return inst, nil
}

// invoke calls an export and returns its first result as an int32. A trap
// marks the instance broken, and the error carries whatever the guest wrote
// to stderr (a Rust panic message, for one).
func (inst *instance) invoke(ctx context.Context, fn api.Function, params ...uint64) (int32, error) {
	res, err := fn.Call(ctx, params...)
	if err != nil {
		inst.broken = true
		if msg := bytes.TrimSpace(inst.stderr.Bytes()); len(msg) > 0 {
			return 0, fmt.Errorf("filtrs: filt-rs trapped: %s: %w", msg, err)
		}
		return 0, fmt.Errorf("filtrs: filt-rs trapped: %w", err)
	}
	if len(res) == 0 {
		return 0, nil
	}
	return int32(uint32(res[0])), nil //nolint:gosec // wasm i32 results are 32 bits wide.
}

// out copies the guest's output buffer.
func (inst *instance) out(ctx context.Context) ([]byte, error) {
	ptr, err := inst.invoke(ctx, inst.outPtr)
	if err != nil {
		return nil, err
	}
	n, err := inst.invoke(ctx, inst.outLen)
	if err != nil {
		return nil, err
	}
	buf, ok := inst.mod.Memory().Read(uint32(ptr), uint32(n)) //nolint:gosec // guest addresses are 32 bits wide.
	if !ok {
		inst.broken = true
		return nil, errGuestMemory
	}
	return bytes.Clone(buf), nil
}

// withBytes copies data into guest memory for the duration of fn.
func (inst *instance) withBytes(ctx context.Context, data []byte, fn func(ptr, n uint64) error) error {
	n := uint64(len(data))
	ptr, err := inst.invoke(ctx, inst.alloc, n)
	if err != nil {
		return err
	}
	if !inst.mod.Memory().Write(uint32(ptr), data) { //nolint:gosec // guest addresses are 32 bits wide.
		inst.broken = true
		return errGuestMemory
	}
	if err = fn(uint64(uint32(ptr)), n); err != nil { //nolint:gosec // guest addresses are 32 bits wide.
		return err
	}
	_, err = inst.invoke(ctx, inst.free, uint64(uint32(ptr)), n) //nolint:gosec // guest addresses are 32 bits wide.
	return err
}

// handle returns the filter's handle in this instance, parsing it here first
// if this instance hasn't seen it yet.
func (inst *instance) handle(ctx context.Context, c *compiled) (uint32, error) {
	if h, ok := inst.handles[c.id]; ok {
		return h, nil
	}

	var h int32
	err := inst.withBytes(ctx, []byte(c.src), func(src, srcLen uint64) error {
		return inst.withBytes(ctx, encodeFunctions(c.fns), func(fns, fnsLen uint64) error {
			var err error
			h, err = inst.invoke(ctx, inst.parse, src, srcLen, fns, fnsLen)
			return err
		})
	})
	if err != nil {
		return 0, err
	}
	if h < 0 {
		msg, err := inst.out(ctx)
		if err != nil {
			return 0, err
		}
		return 0, &Error{Expr: c.src, Message: string(msg)}
	}

	inst.handles[c.id] = uint32(h)
	return uint32(h), nil
}

func (inst *instance) forget(ctx context.Context, id uint64) {
	h, ok := inst.handles[id]
	if !ok {
		return
	}
	delete(inst.handles, id)
	_, _ = inst.invoke(ctx, inst.drop, uint64(h))
}

func encodeFunctions(fns []Function) []byte {
	if len(fns) == 0 {
		return nil
	}
	buf := binary.LittleEndian.AppendUint32(nil, uint32(len(fns))) //nolint:gosec // bounded by memory.
	for _, fn := range fns {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(fn.Arity())) //nolint:gosec // arity is small.
		buf = appendString(buf, fn.Name())
	}
	return buf
}
