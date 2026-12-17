package core

import (
	"sync"

	"go.uber.org/zap"
)

type poolStateEntry struct {
	state  *InstanceState
	config Config
	refs   int
}

var (
	lock         sync.Mutex
	activeEntry  *poolStateEntry
	stateEntries = make(map[*InstanceState]*poolStateEntry)
)

// PrepareInstance validates config and returns an immutable-config Instance for a
// candidate Caddy generation without mutating or closing any active generation.
// Compatible generations share the active InstanceState; incompatible ones allocate
// a staged InstanceState that becomes active only upon CommitInstance.
func PrepareInstance(config Config, logger *zap.Logger) (*Instance, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}

	lock.Lock()
	defer lock.Unlock()

	if activeEntry != nil && activeEntry.config.StateCompatible(&config) {
		activeEntry.refs++
		return &Instance{
			Config:        config,
			InstanceState: activeEntry.state,
		}, nil
	}

	state, pendingElems, blocklistElems, approvalElems, err := NewInstanceState(config)
	if err != nil {
		return nil, err
	}
	if logger != nil {
		logger.Info("cerberus state initialized",
			zap.Int64("pending_elems", pendingElems),
			zap.Int64("blocklist_elems", blocklistElems),
			zap.Int64("approval_elems", approvalElems),
		)
	}
	entry := &poolStateEntry{
		state:  state,
		config: config,
		refs:   1,
	}
	stateEntries[state] = entry
	return &Instance{
		Config:        config,
		InstanceState: state,
	}, nil
}

// CommitInstance promotes inst's InstanceState to be the active shared state for
// future compatible reloads once Caddy has committed the generation.
func CommitInstance(inst *Instance) {
	if inst == nil || inst.InstanceState == nil {
		return
	}
	lock.Lock()
	defer lock.Unlock()
	if entry, ok := stateEntries[inst.InstanceState]; ok {
		activeEntry = entry
	}
}

// ReleaseInstance releases a generation's reference to inst.InstanceState,
// closing it only once no live or staged generation references it.
func ReleaseInstance(inst *Instance) {
	if inst == nil || inst.InstanceState == nil {
		return
	}
	var toClose *InstanceState
	lock.Lock()
	if entry, ok := stateEntries[inst.InstanceState]; ok {
		entry.refs--
		if entry.refs <= 0 {
			delete(stateEntries, inst.InstanceState)
			if activeEntry == entry {
				activeEntry = nil
			}
			toClose = entry.state
		}
	}
	lock.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}

// GetInstance prepares and immediately commits an immutable-config Instance.
// Existing live instances from prior generations keep their own Config untouched.
func GetInstance(config Config, logger *zap.Logger) (*Instance, error) {
	inst, err := PrepareInstance(config, logger)
	if err != nil {
		return nil, err
	}
	CommitInstance(inst)
	return inst, nil
}
