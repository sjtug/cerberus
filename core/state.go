package core

import (
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"

	"github.com/elastic/go-freelru"
	"github.com/google/uuid"
	"github.com/sjtug/cerberus/internal/expiremap"
	"github.com/sjtug/cerberus/internal/ipblock"
	"github.com/zeebo/xxh3"
)

const (
	FreeLRUInternalCost = 20
	PendingItemCost     = FreeLRUInternalCost + int64(unsafe.Sizeof(ipblock.IPBlock{})) + int64(unsafe.Sizeof(&atomic.Int32{})) + int64(unsafe.Sizeof(atomic.Int32{}))
	BlocklistItemCost   = FreeLRUInternalCost + int64(unsafe.Sizeof(ipblock.IPBlock{}))
	ApprovalItemCost    = FreeLRUInternalCost + int64(unsafe.Sizeof(uuid.UUID{})) + int64(unsafe.Sizeof(&atomic.Int32{})) + int64(unsafe.Sizeof(atomic.Int32{}))
	SolvesItemCost      = FreeLRUInternalCost + int64(unsafe.Sizeof(ipblock.IPBlock{})) + int64(unsafe.Sizeof(&solveCounter{})) + int64(unsafe.Sizeof(solveCounter{}))
)

// approvalBudget is what one approval can spend; a request costs a share of it set by its route.
const approvalBudget = 1 << 30

// An idle solve counter has decayed to almost nothing by then.
const solvesTTL = 12 * SolveHalfLife

func hashIPBlock(ip ipblock.IPBlock) uint32 {
	data := ip.ToUint64()

	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], data)

	hash := xxh3.Hash(buf[:])
	return uint32(hash & 0xffffffff)
}

func hashUUID(id uuid.UUID) uint32 {
	hash := xxh3.Hash(id[:])
	return uint32(hash & 0xffffffff)
}

type stepUpKey struct {
	approvalID uuid.UUID
	difficulty int
}

func hashStepUpKey(k stepUpKey) uint32 {
	var buf [20]byte
	copy(buf[:16], k.approvalID[:])
	binary.BigEndian.PutUint32(buf[16:], uint32(k.difficulty)) // #nosec G115 -- difficulty is bounded by MaxSupportedDifficulty
	hash := xxh3.Hash(buf[:])
	return uint32(hash & 0xffffffff)
}

type InstanceState struct {
	fp            string
	pending       freelru.Cache[ipblock.IPBlock, *atomic.Int32]
	blocklist     freelru.Cache[ipblock.IPBlock, struct{}]
	approval      freelru.Cache[uuid.UUID, *atomic.Int32]
	solves        freelru.Cache[ipblock.IPBlock, *solveCounter]
	usedNonce     *expiremap.ExpireMap[uint32, struct{}]
	stepUpPending *expiremap.ExpireMap[stepUpKey, struct{}]
	pendingTTL    time.Duration
	stop          chan struct{}
	closeOnce     sync.Once
}

// initLRU creates and initializes an LRU cache with the given parameters
func initLRU[K comparable, V any](
	elems uint32,
	hashFunc func(K) uint32,
	ttl time.Duration,
	stop chan struct{},
	purgeInterval time.Duration,
) (freelru.Cache[K, V], error) {
	cache, err := freelru.NewSharded[K, V](elems, hashFunc)
	if err != nil {
		return nil, err
	}
	cache.SetLifetime(ttl)

	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(purgeInterval):
				cache.PurgeExpired()
			}
		}
	}()

	return cache, nil
}

// initUsedNonce creates and initializes an ExpireMap for tracking used nonces
func initUsedNonce(stop chan struct{}, purgeInterval time.Duration) *expiremap.ExpireMap[uint32, struct{}] {
	usedNonce := expiremap.NewExpireMap[uint32, struct{}](func(x uint32) uint32 {
		return x
	})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(purgeInterval):
				usedNonce.PurgeExpired()
			}
		}
	}()
	return usedNonce
}

func NewInstanceState(config Config) (*InstanceState, int64, int64, int64, error) {
	uuid.EnableRandPool()

	stop := make(chan struct{})

	pendingMaxMemUsage := config.MaxMemUsage / 10
	blocklistMaxMemUsage := config.MaxMemUsage / 10
	approvalMaxMemUsage := config.MaxMemUsage * 7 / 10
	solvesMaxMemUsage := config.MaxMemUsage / 10

	pendingElems := uint32(pendingMaxMemUsage / PendingItemCost) // #nosec G115 we trust config input
	pending, err := initLRU[ipblock.IPBlock, *atomic.Int32](
		pendingElems,
		hashIPBlock,
		config.PendingTTL,
		stop,
		37*time.Second,
	)
	if err != nil {
		return nil, 0, 0, 0, err
	}

	blocklistElems := uint32(blocklistMaxMemUsage / BlocklistItemCost) // #nosec G115 we trust config input
	blocklist, err := initLRU[ipblock.IPBlock, struct{}](
		blocklistElems,
		hashIPBlock,
		config.BlockTTL,
		stop,
		61*time.Second,
	)
	if err != nil {
		return nil, 0, 0, 0, err
	}

	approvalElems := uint32(approvalMaxMemUsage / ApprovalItemCost) // #nosec G115 we trust config input
	approval, err := initLRU[uuid.UUID, *atomic.Int32](
		approvalElems,
		hashUUID,
		config.ApprovalTTL,
		stop,
		43*time.Second,
	)
	if err != nil {
		return nil, 0, 0, 0, err
	}

	solves, err := initLRU[ipblock.IPBlock, *solveCounter](
		uint32(solvesMaxMemUsage/SolvesItemCost), // #nosec G115 we trust config input
		hashIPBlock,
		solvesTTL,
		stop,
		59*time.Second,
	)
	if err != nil {
		return nil, 0, 0, 0, err
	}

	usedNonce := initUsedNonce(stop, 41*time.Second)
	stepUpPending := expiremap.NewExpireMap[stepUpKey, struct{}](hashStepUpKey)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(47 * time.Second):
				stepUpPending.PurgeExpired()
			}
		}
	}()

	fp := sha256.Sum256(config.ed25519Key.Seed())

	return &InstanceState{
		fp:            hex.EncodeToString(fp[:]),
		pending:       pending,
		blocklist:     blocklist,
		approval:      approval,
		solves:        solves,
		usedNonce:     usedNonce,
		stepUpPending: stepUpPending,
		pendingTTL:    config.PendingTTL,
		stop:          stop,
	}, int64(pendingElems), int64(blocklistElems), int64(approvalElems), nil
}

func (s *InstanceState) GetFingerprint() string {
	return s.fp
}

func (s *InstanceState) IncPending(ip ipblock.IPBlock) int32 {
	counter, ok := s.pending.Get(ip)
	if ok {
		return counter.Add(1)
	}

	var newCounter atomic.Int32
	newCounter.Store(1)
	s.pending.Add(ip, &newCounter)
	return 1
}

func (s *InstanceState) DecPending(ip ipblock.IPBlock) int32 {
	counter, ok := s.pending.Get(ip)
	if ok {
		count := counter.Add(-1)
		if count <= 0 {
			s.pending.Remove(ip)
			return 0
		}
		return count
	}

	return 0
}

func (s *InstanceState) RemovePending(ip ipblock.IPBlock) bool {
	return s.pending.Remove(ip)
}

func (s *InstanceState) InsertBlocklist(ip ipblock.IPBlock) {
	s.blocklist.Add(ip, struct{}{})
}

func (s *InstanceState) ContainsBlocklist(ip ipblock.IPBlock) bool {
	_, ok := s.blocklist.Get(ip)
	return ok
}

// AddSolve counts a solved challenge towards the escalation of ip.
func (s *InstanceState) AddSolve(ip ipblock.IPBlock) {
	now := time.Now()
	if counter, ok := s.solves.GetAndRefresh(ip, solvesTTL); ok {
		counter.add(1, now)
		return
	}
	s.solves.Add(ip, &solveCounter{count: 1, last: now})
}

// Escalation returns the extra difficulty for new challenges of ip.
func (s *InstanceState) Escalation(ip ipblock.IPBlock, after int) int {
	counter, ok := s.solves.Get(ip)
	if !ok {
		return 0
	}
	return escalationBits(counter.add(0, time.Now()), after)
}

// IssueApproval issues a new approval ID and returns it
func (s *InstanceState) IssueApproval() uuid.UUID {
	id := uuid.New()

	var budget atomic.Int32
	budget.Store(approvalBudget)

	s.approval.Add(id, &budget)
	return id
}

// UseApproval spends 1/accesses of the approval and returns whether the request is allowed.
// The last request may overspend, so an approval never allows more than accesses such requests
// and partly spent approvals stay useful on costlier routes.
func (s *InstanceState) UseApproval(id uuid.UUID, accesses int32) bool {
	budget, ok := s.approval.Get(id)
	if !ok {
		return false
	}
	accesses = max(accesses, 1)
	cost := (approvalBudget-1)/accesses + 1
	for {
		left := budget.Load()
		if left <= 0 {
			s.approval.Remove(id)
			return false
		}
		if budget.CompareAndSwap(left, max(left-cost, 0)) {
			return true
		}
	}
}

// HasApproval checks whether approval ID still has remaining uses without decrementing it.
func (s *InstanceState) HasApproval(id uuid.UUID) bool {
	counter, ok := s.approval.Get(id)
	return ok && counter.Load() > 0
}

// MarkStepUpPending deduplicates pending-counter increments for repeated step-up
// requests from the same active approval and target difficulty within PendingTTL.
// Returns true if this is the first pending step-up for (id, difficulty).
func (s *InstanceState) MarkStepUpPending(id uuid.UUID, difficulty int) bool {
	if s.stepUpPending == nil {
		return true
	}
	return s.stepUpPending.SetIfAbsent(stepUpKey{approvalID: id, difficulty: difficulty}, struct{}{}, s.pendingTTL)
}

// ContainsUsedNonce reports whether nonce has already been used without mutating the cache.
func (s *InstanceState) ContainsUsedNonce(nonce uint32) bool {
	_, ok := s.usedNonce.Get(nonce)
	return ok
}

// InsertUsedNonce inserts a nonce into the usedNonce map.
// Returns true if the nonce was inserted, false if it was already present.
func (s *InstanceState) InsertUsedNonce(nonce uint32) bool {
	return s.usedNonce.SetIfAbsent(nonce, struct{}{}, NonceTTL)
}

func (s *InstanceState) Close() {
	s.closeOnce.Do(func() {
		close(s.stop)
	})
}
