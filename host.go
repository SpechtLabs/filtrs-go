package filtrs

import (
	"context"
	"fmt"

	"github.com/tetratelabs/wazero/api"
)

// matchCall is the state of one Matches call, shared with the host functions
// the guest calls back into while it evaluates.
type matchCall struct {
	target Filterable

	// err is the first error a property or function value couldn't be
	// encoded with; Matches returns it.
	err error
	// panicked holds a panic from the caller's Get or a Function, which
	// Matches re-raises once the guest has finished.
	panicked any

	fns      []Function
	didPanic bool
}

func (c *matchCall) fail(err error) {
	if c.err == nil {
		c.err = err
	}
}

// protect runs fn, turning a panic into a deferred one: unwinding through the
// guest would leave it mid-call, so the panic is held until it returns.
func (c *matchCall) protect(fn func() any) (v any) {
	defer func() {
		if r := recover(); r != nil {
			if !c.didPanic {
				c.didPanic, c.panicked = true, r
			}
			v = nil
		}
	}()
	return fn()
}

func current(ctx context.Context) *instance {
	inst, _ := ctx.Value(instanceKey{}).(*instance)
	return inst
}

// stage encodes v for the guest to take, and returns its length.
func (inst *instance) stage(v any, what string) uint64 {
	var (
		buf []byte
		err error
	)
	// A Valuer is user code too, so its panics are held like Get's.
	inst.call.protect(func() any { buf, err = appendValue(nil, v); return nil })
	if err != nil {
		inst.call.fail(fmt.Errorf("filtrs: %s: %w", what, err))
	}
	if buf == nil || err != nil {
		buf = []byte{tagNull}
	}
	inst.staged = buf
	return uint64(len(buf))
}

// hostGet serves get(key, key_len) -> len.
func hostGet(ctx context.Context, m api.Module, stack []uint64) {
	inst := current(ctx)
	key, ok := m.Memory().Read(api.DecodeU32(stack[0]), api.DecodeU32(stack[1]))
	if inst == nil || inst.call == nil || !ok {
		stack[0] = 0 // nothing to take: the guest reads null
		return
	}
	name := string(key)
	v := inst.call.protect(func() any { return inst.call.target.Get(name) })
	stack[0] = inst.stage(v, fmt.Sprintf("property %q", name))
}

// hostCall serves call(fn_id, args, args_len) -> len.
func hostCall(ctx context.Context, m api.Module, stack []uint64) {
	inst := current(ctx)
	id := api.DecodeU32(stack[0])
	raw, ok := m.Memory().Read(api.DecodeU32(stack[1]), api.DecodeU32(stack[2]))
	if inst == nil || inst.call == nil || !ok || int(id) >= len(inst.call.fns) {
		stack[0] = 0 // nothing to take: the guest reads null
		return
	}

	fn := inst.call.fns[id]
	args, err := decodeArgs(raw)
	if err != nil {
		inst.call.fail(fmt.Errorf("filtrs: function %s: %w", fn.Name(), err))
		stack[0] = 0
		return
	}
	v := inst.call.protect(func() any { return fn.Call(args) })
	stack[0] = inst.stage(v, "function "+fn.Name())
}

// hostTake serves take(dst).
func hostTake(ctx context.Context, m api.Module, stack []uint64) {
	inst := current(ctx)
	if inst == nil {
		return
	}
	m.Memory().Write(api.DecodeU32(stack[0]), inst.staged)
	inst.staged = nil
}
