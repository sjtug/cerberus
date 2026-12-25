// Package hashwx evaluates HashWX (https://github.com/tevador/hashwx) by running
// the same hashwx.wasm the browser uses in its interpreted mode, so no cgo is needed.
package hashwx

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"runtime"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// SeedSize is the size of the seed passed to hashwx_make.
const SeedSize = 32

const (
	typeInterpreted = 0
	ctxNotSupported = 0xffffffff
)

//go:embed dist/hashwx.wasm
var wasmBinary []byte

type instance struct {
	mod      api.Module
	make     api.Function
	exec     api.Function
	ctx      uint64
	seedAddr uint32
}

var compile = sync.OnceValues(func() (*module, error) {
	return newModule(wazero.NewRuntimeConfig())
})

func newModule(cfg wazero.RuntimeConfig) (*module, error) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	compiled, err := rt.CompileModule(ctx, wasmBinary)
	if err != nil {
		return nil, fmt.Errorf("compile hashwx.wasm: %w", err)
	}
	return &module{rt: rt, compiled: compiled, idle: make(chan *instance, runtime.GOMAXPROCS(0))}, nil
}

type module struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	// Instances must be closed explicitly or the runtime keeps them alive, so
	// the pool is bounded rather than a sync.Pool.
	idle chan *instance
}

func (m *module) newInstance(ctx context.Context) (*instance, error) {
	// An empty name lets several instances coexist; each has its own memory and hashwx context.
	cfg := wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize")
	mod, err := m.rt.InstantiateModule(ctx, m.compiled, cfg)
	if err != nil {
		return nil, fmt.Errorf("instantiate hashwx.wasm: %w", err)
	}

	res, err := mod.ExportedFunction("hashwx_alloc").Call(ctx, typeInterpreted)
	if err != nil {
		return nil, fmt.Errorf("hashwx_alloc: %w", err)
	}
	hctx := uint64(api.DecodeU32(res[0]))
	if hctx == 0 || hctx == ctxNotSupported {
		return nil, errors.New("hashwx_alloc failed")
	}

	res, err = mod.ExportedFunction("hashwx_seed").Call(ctx, hctx)
	if err != nil {
		return nil, fmt.Errorf("hashwx_seed: %w", err)
	}

	return &instance{
		mod:      mod,
		make:     mod.ExportedFunction("hashwx_make"),
		exec:     mod.ExportedFunction("hashwx_exec"),
		ctx:      hctx,
		seedAddr: api.DecodeU32(res[0]),
	}, nil
}

func (i *instance) hash(ctx context.Context, seed *[SeedSize]byte, nonce uint64) (uint64, error) {
	if !i.mod.Memory().Write(i.seedAddr, seed[:]) {
		return 0, errors.New("seed out of range")
	}
	if _, err := i.make.Call(ctx, i.ctx, uint64(i.seedAddr)); err != nil {
		return 0, fmt.Errorf("hashwx_make: %w", err)
	}
	res, err := i.exec.Call(ctx, i.ctx, nonce)
	if err != nil {
		return 0, fmt.Errorf("hashwx_exec: %w", err)
	}
	return res[0], nil
}

// Init compiles hashwx.wasm so the first Hash call does not pay for it.
func Init() error {
	_, err := compile()
	return err
}

// Hash builds the HashWX function for seed and evaluates it on nonce.
// It is safe for concurrent use.
func Hash(seed *[SeedSize]byte, nonce uint64) (uint64, error) {
	m, err := compile()
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	var inst *instance
	select {
	case inst = <-m.idle:
	default:
		inst, err = m.newInstance(ctx)
		if err != nil {
			return 0, err
		}
	}

	h, err := inst.hash(ctx, seed, nonce)
	if err != nil {
		// A trapped instance may be left in an inconsistent state.
		_ = inst.mod.Close(ctx)
		return 0, err
	}
	select {
	case m.idle <- inst:
	default:
		_ = inst.mod.Close(ctx)
	}
	return h, nil
}
