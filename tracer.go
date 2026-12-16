package firehose

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"math/big"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	eth "github.com/streamingfast/eth-go"
	"github.com/streamingfast/eth-go/rlp"
	pbeth "github.com/streamingfast/firehose-ethereum/types/pb/sf/ethereum/type/v2"
	"golang.org/x/crypto/sha3"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const ProtocolVersion = Protocol3_1

// Supported values of Config.Protocol.
const (
	Protocol3_1 = "3.1"
	Protocol4_0 = "4.0"
)

// VM error messages that indicate reverted state
// These match the error strings from go-ethereum/core/vm/errors.go
// We use string matching instead of errors.Is to avoid importing the vm package
const (
	TextExecutionRevertedErr           = "execution reverted"
	TextInsufficientBalanceTransferErr = "insufficient balance for transfer"
	TextMaxCallDepthErr                = "max call depth exceeded"
)

var (
	// bigZero represents the big.Int value of zero
	bigZero = big.NewInt(0)
)

// Tracer is the main Firehose tracer that captures EVM execution and produces
// protobuf blocks for indexing. It can operate in two modes:
// - Coordinator mode (default): Manages block-level state and transaction traces
// - Isolated mode: Used for parallel per-transaction tracing
type Tracer struct {
	// Global state
	outputWriter              io.Writer
	initSent                  *atomic.Bool
	config                    *Config
	chainConfig               *ChainConfig
	hasher                    hash.Hash // Keccak256 hasher instance (non-concurrent safe)
	hasherBuf                 [32]byte  // Keccak256 hasher result buffer (non-concurrent safe)
	tracerID                  string
	concurrentFlushQueue      *ConcurrentFlushQueue
	concurrentFlushBufferSize int
	blockLine                 blockLineBuffers // Reused across blocks; only touched by writeBlock

	// Block state
	block                       *pbeth.Block
	blockBaseFee                *big.Int
	blockOrdinal                *Ordinal
	blockFinality               *FinalityStatus
	blockRules                  Rules // Fork rules for current block (computed once per block)
	blockReorderOrdinal         bool
	blockReorderOrdinalSnapshot uint64
	blockReorderOrdinalOnce     sync.Once
	blockIsGenesis              bool
	blockStartedAt              time.Time // Wall clock of OnBlockStart, protocol 4.0 timings
	blockFirstSeenAt            time.Time // BlockEvent.FirstSeenAt, protocol 4.0 timings

	// Transaction state
	transaction            *pbeth.TransactionTrace
	transactionLogIndex    uint32
	transactionStateReader StateReader // State reader for current transaction (from TxEvent)
	inSystemCall           bool

	// KECCAK256 preimages of the current transaction or system call, kept as raw bytes until
	// it ends, see attachStorageSlotPreimages
	transactionKeccakPreimages []recordedPreimage

	// Input and return data passed to the internal calls of the current transaction or system call
	// so far, counted in full even once call_data_limit.go truncates what is recorded.
	transactionCallInputBytes  int
	transactionReturnDataBytes int

	// Whether the current transaction or system call already logged its first truncation.
	transactionCallInputTruncationLogged  bool
	transactionReturnDataTruncationLogged bool

	// Transaction interrupted by a system call started within it, restored when the system call ends
	interruptedTransaction *interruptedTransactionState

	// Parallel execution / isolated tracer state
	// These fields support parallel transaction execution:
	// - transactionIsolated: true = isolated mode, false = coordinator mode
	// - transactionTransient: holds completed transaction until OnTxCommit (isolated mode only)
	// - commitMutex: serializes concurrent OnTxCommit calls (coordinator mode only)
	// - coordinator: reference to coordinator tracer (isolated mode only)
	transactionIsolated  bool                    // true = isolated mode, false = coordinator mode
	transactionTransient *pbeth.TransactionTrace // Completed transaction awaiting commit (isolated mode only)
	transactionDropped   bool                    // Transaction ended without a receipt and was dropped, nothing to commit (isolated mode only)
	commitMutex          sync.Mutex              // Serializes OnTxCommit calls (coordinator mode only)
	coordinator          *Tracer                 // Reference to coordinator tracer (isolated mode only)

	// Call state
	callStack                    *CallStack
	deferredCallState            *DeferredCallState
	latestCallEnterSuicided      bool
	latestCallEnterSuicidedDepth int // Depth of the SELFDESTRUCT OnCallEnter (for native validator)

	// Chain-specific state (used via optional hooks)
	// These fields are included in the shared Tracer to support chains that need them:
	// - BNB: inSystemTx for system transaction tracking
	// - Optimism/Katana: flash block execution via FlashBlock in BlockEvent
	// - Polygon: State sync receipt handling
	// They remain zero/nil if the hooks are never called.
	//
	// flashBlockIndex is nil when not in a flash block, or points to the current flash
	// block's index when processing a flash block iteration. The pointer persists across
	// resetBlock so the previous index can be validated when the next flash block starts.
	flashBlockIndex           *uint64             // nil = not a flash block; non-nil = current flash block index; persists across resetBlock
	flashBlockIsFinal         bool                // true when current flash block is the final iteration for its block number
	snapshotForNextFlashBlock *flashBlockSnapshot // Snapshot for the next flash block iteration; persists across resetBlock

	// System calls tracking (used in some chains via OnSystemCallStart/End hooks)
	systemCalls []*pbeth.Call
}

// flashBlockSnapshot holds the state of a flash block at a snapshot point in time.
// It is used to restore state at the start of the next flash block iteration,
// allowing each iteration to include all data from the previous snapshot point.
type flashBlockSnapshot struct {
	block             *pbeth.Block // The block at snapshot time (source for slice restoration)
	txTracesLen       int          // Number of transaction traces at snapshot time
	systemCallsLen    int          // Number of system calls at snapshot time
	balanceChangesLen int          // Number of balance changes at snapshot time
	codeChangesLen    int          // Number of code changes at snapshot time
	ordinal           uint64       // Block ordinal value at snapshot time
	flashIndex        uint64       // Flash block index at snapshot time (for validation)
}

// NewTracer creates a new Firehose tracer with the given configuration.
func NewTracer(config *Config) *Tracer {
	if config == nil {
		config = &Config{}
	}

	if config.OutputWriter == nil {
		config.OutputWriter = os.Stdout
	}

	switch config.protocolOrDefault() {
	case Protocol3_1, Protocol4_0:
	default:
		panic(fmt.Errorf("unsupported Firehose protocol %q, expected %q or %q", config.Protocol, Protocol3_1, Protocol4_0))
	}

	tracer := &Tracer{
		blockLine: blockLineBuffers{protocol: config.protocolOrDefault()},

		// Global state
		outputWriter:              config.OutputWriter,
		initSent:                  new(atomic.Bool),
		config:                    config,
		chainConfig:               config.ChainConfig,
		hasher:                    sha3.NewLegacyKeccak256(),
		tracerID:                  "global",
		concurrentFlushBufferSize: 100,

		// Block state
		blockOrdinal:  &Ordinal{},
		blockFinality: &FinalityStatus{},

		// Transaction state
		transactionLogIndex: 0,

		// Call state
		callStack:               NewCallStack(),
		deferredCallState:       NewDeferredCallState(),
		latestCallEnterSuicided: false,
	}

	// Set up concurrent flushing if enabled
	if config.EnableConcurrentFlushing && config.ConcurrentBufferSize > 0 {
		tracer.concurrentFlushQueue = NewConcurrentFlushQueue(
			config.ConcurrentBufferSize,
			tracer.writeBlock,
			func() {}, // No additional flush needed
		)
		tracer.concurrentFlushQueue.Start()
	}

	return tracer
}

// GetConfig returns the tracer's runtime configuration.
func (t *Tracer) GetConfig() *Config {
	return t.config
}

// resetBlock resets the block state only (not transaction or call state)
func (t *Tracer) resetBlock() {
	t.block = nil
	t.blockBaseFee = nil
	t.blockOrdinal.Reset()
	t.blockFinality.Reset()
	t.blockRules = Rules{}
	t.blockReorderOrdinal = false
	t.blockReorderOrdinalSnapshot = 0
	t.blockReorderOrdinalOnce = sync.Once{}
	t.blockIsGenesis = false
	t.blockStartedAt = time.Time{}
	t.blockFirstSeenAt = time.Time{}
	t.interruptedTransaction = nil
	// Set to nil to signal "not currently in a flash block" for the next block.
	// The pointer itself may have been non-nil during the block just ended;
	// we clear it here so IsFlashBlock() returns false between blocks.
	// snapshotForNextFlashBlock is intentionally NOT reset: it persists until
	// the next flash block iteration picks it up or a new block number discards it
	// (handled in handleFlashBlockStart).
	t.flashBlockIndex = nil
	t.flashBlockIsFinal = false
}

// resetTransaction resets the transaction state and call state in one shot
func (t *Tracer) resetTransaction() {
	t.transaction = nil
	t.transactionLogIndex = 0
	t.transactionStateReader = nil
	t.inSystemCall = false
	t.transactionTransient = nil
	t.transactionKeccakPreimages = nil
	t.transactionCallInputBytes = 0
	t.transactionReturnDataBytes = 0
	t.transactionCallInputTruncationLogged = false
	t.transactionReturnDataTruncationLogged = false

	t.callStack.Reset()
	t.latestCallEnterSuicided = false
	t.deferredCallState.Reset()
}

// OnBlockchainInit is called once when the blockchain is initialized.
// The optional configFunc, if non-nil, is called after chain config is set and allows
// the caller to tweak Config fields based on chain-specific knowledge available at init time
// (e.g. setting a chain-specific flag based on chain ID).
func (t *Tracer) OnBlockchainInit(nodeName string, nodeVersion string, chainConfig *ChainConfig, configFunc func(*Config)) {
	if wasNeverSent := t.initSent.CompareAndSwap(false, true); wasNeverSent {
		if t.config.protocolOrDefault() == Protocol4_0 {
			line, err := protocolInitLine(nodeName, nodeVersion)
			if err != nil {
				panic(fmt.Errorf("invalid protocol 4.0 init: %w", err))
			}
			t.flushToFirehose(line)
		} else {
			t.printToFirehose("FIRE INIT", ProtocolVersion, "firehose-evm-tracer/"+nodeName, nodeVersion)
		}
	} else {
		panic("OnBlockchainInit was called more than once")
	}

	t.chainConfig = chainConfig
	if t.chainConfig.SetCodeAuthRecovery == nil {
		t.chainConfig.SetCodeAuthRecovery = DefaultSetCodeAuthRecovery
	}

	if configFunc != nil {
		configFunc(t.config)
	}

	firehoseInfo("tracer initialized (chain_id=%d)", chainConfig.ChainID)
}

// OnGenesisBlock is called for the genesis block
func (t *Tracer) OnGenesisBlock(event BlockEvent, alloc GenesisAlloc) {
	if t.config.IgnoreGenesisBlock {
		return
	}

	firehoseInfo("genesis block (number=%d hash=%x)", event.Block.Number, event.Block.Hash)
	t.ensureBlockChainInit()

	// Going to be reset in OnBlockEnd
	t.blockIsGenesis = true

	// Start block
	t.OnBlockStart(event)

	// Create a synthetic transaction to hold all genesis changes
	// This matches the native tracer behavior (creating a synthetic empty transaction)
	zeroAddr := [20]byte{}
	t.OnTxStart(TxEvent{Hash: [32]byte{}, From: [20]byte{}, To: &zeroAddr}, nil)

	// Create a synthetic call to hold the changes
	// The CALL from zero address to zero address represents the genesis allocation
	// depth=0, type=CALL(0xf1), from=zero, to=zero, input=nil, gas=0, value=nil
	t.OnCallEnter(0, byte(CallTypeCall), [20]byte{}, [20]byte{}, nil, 0, nil)

	// Process genesis allocation in deterministic order (sorted by address)
	for _, addr := range sortedGenesisAddresses(alloc) {
		account := alloc[addr]

		// Balance change (if non-zero)
		if account.Balance != nil && account.Balance.Sign() != 0 {
			t.OnBalanceChange(addr, bigZero, account.Balance, pbeth.BalanceChange_REASON_GENESIS_BALANCE)
		}

		// Code change (if code exists)
		if len(account.Code) > 0 {
			codeHash := hashBytes(account.Code)
			t.OnCodeChange(addr, EmptyHash, codeHash, nil, account.Code)
		}

		// Nonce change (if non-zero)
		if account.Nonce > 0 {
			t.OnNonceChange(addr, 0, account.Nonce)
		}

		// Storage changes (sorted by key for determinism)
		for _, key := range sortedStorageKeys(account.Storage) {
			value := account.Storage[key]
			t.OnStorageChange(addr, key, EmptyHash, value)
		}
	}

	// End the synthetic call (output=nil, gasUsed=0, err=nil, reverted=false)
	t.OnCallExit(0, nil, 0, nil, false) // Genesis synthetic call is at depth 0

	// End the synthetic transaction with a successful receipt
	// Include StateRoot from the genesis block header (matches native tracer behavior)
	t.OnTxEnd(&ReceiptData{
		TransactionIndex:  0,
		Status:            1, // Success
		GasUsed:           0,
		LogsBloom:         [256]byte{}, // Empty bloom for genesis (no logs)
		CumulativeGasUsed: 0,
		Logs:              nil,
		StateRoot:         event.Block.Root[:], // Genesis block state root
	}, nil)

	// End the block
	t.OnBlockEnd(nil)
}

// hashBytes computes the Keccak256 hash of the given data
func hashBytes(data []byte) [32]byte {
	hash := eth.Keccak256(data)
	var result [32]byte
	copy(result[:], hash)
	return result
}

// sortedGenesisAddresses returns genesis allocation addresses in deterministic sorted order
// Sorting is done by comparing address bytes to ensure consistent ordering across runs
func sortedGenesisAddresses(alloc GenesisAlloc) [][20]byte {
	addresses := make([][20]byte, 0, len(alloc))
	for addr := range alloc {
		addresses = append(addresses, addr)
	}

	slices.SortFunc(addresses, func(a, b [20]byte) int {
		return bytes.Compare(a[:], b[:])
	})

	return addresses
}

// sortedStorageKeys returns storage keys in deterministic sorted order
// Sorting is done by comparing key bytes to ensure consistent ordering across runs
func sortedStorageKeys(storage map[[32]byte][32]byte) [][32]byte {
	keys := make([][32]byte, 0, len(storage))
	for key := range storage {
		keys = append(keys, key)
	}

	slices.SortFunc(keys, func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})

	return keys
}

// OnBlockStart is called at the beginning of block processing
func (t *Tracer) OnBlockStart(event BlockEvent) {
	t.ensureBlockChainInit()

	block := event.Block

	// Handle flash block sequencing (validation + state setup)
	if event.FlashBlock != nil {
		t.handleFlashBlockStart(event.FlashBlock, block.Number)
	}

	// Compute block rules for this block (block-scoped fork flags)
	if event.Rules != nil {
		t.blockRules = *event.Rules
	} else {
		t.blockRules = t.chainConfig.Rules(new(big.Int).SetUint64(block.Number), block.IsMerge, block.Time)
	}
	firehoseInfo("block start (number=%d hash=%x flash_block=%t has_snapshot=%t)", block.Number, block.Hash, t.IsFlashBlock(), t.snapshotForNextFlashBlock != nil)

	t.blockStartedAt = time.Now()
	t.blockFirstSeenAt = event.FirstSeenAt

	// Create protobuf block
	t.block = &pbeth.Block{
		Hash:   block.Hash[:],
		Number: block.Number,
		Header: t.newBlockHeaderFromBlockData(block),
		Ver:    5, // Protocol version 5
		Size:   block.Size,
	}

	// Restore state from flash block snapshot when starting a flash block iteration
	if t.IsFlashBlock() {
		t.restoreFlashBlockSnapshot()
	}

	// Add uncles
	for _, uncle := range block.Uncles {
		t.block.Uncles = append(t.block.Uncles, t.newBlockHeaderFromUncleData(uncle))
	}

	// Set base fee
	if block.BaseFee != nil {
		t.blockBaseFee = new(big.Int).Set(block.BaseFee)
	}

	// Add withdrawals if present
	if len(block.Withdrawals) > 0 {
		t.block.Withdrawals = make([]*pbeth.Withdrawal, len(block.Withdrawals))
		for i, w := range block.Withdrawals {
			t.block.Withdrawals[i] = &pbeth.Withdrawal{
				Index:          w.Index,
				ValidatorIndex: w.ValidatorIndex,
				Address:        w.Address[:],
				Amount:         w.Amount,
			}
		}
	}

	// Populate finality status
	if event.Finalized != nil {
		t.blockFinality.SetLastFinalizedBlock(event.Finalized.Number)
	}
}

// handleFlashBlockStart validates and sets up state for a new flash block iteration.
// It validates that the index strictly advances within the same block number and
// discards stale snapshots when the block number changes.
func (t *Tracer) handleFlashBlockStart(fb *FlashBlockData, blockNumber uint64) {
	// If there is an existing snapshot, validate or discard it
	if snap := t.snapshotForNextFlashBlock; snap != nil {
		if snap.block.Number == blockNumber {
			// Same block number: flash block index must strictly advance
			if fb.Idx <= snap.flashIndex {
				t.panicInvalidState(fmt.Sprintf(
					"flash block index must be strictly greater than previous: block=%d last_idx=%d new_idx=%d",
					blockNumber, snap.flashIndex, fb.Idx), 3)
			}
		} else {
			// Different block number: discard stale snapshot
			t.snapshotForNextFlashBlock = nil
		}
	}

	// Store the current flash block index (non-nil pointer signals "is flash block")
	idx := fb.Idx
	t.flashBlockIndex = &idx
	t.flashBlockIsFinal = fb.IsFinal
}

// restoreFlashBlockSnapshot restores block state from the snapshot taken in the previous
// flash block iteration. Slice contents (tx traces, system calls, balance changes, code
// changes) and the ordinal are all restored to their snapshot-point values.
// This is a no-op when no snapshot exists (first flash block iteration).
func (t *Tracer) restoreFlashBlockSnapshot() {
	snap := t.snapshotForNextFlashBlock
	if snap == nil {
		return
	}

	prevBlock := snap.block
	t.block.TransactionTraces = append(t.block.TransactionTraces, prevBlock.TransactionTraces[:snap.txTracesLen]...)
	if snap.systemCallsLen > 0 && prevBlock.SystemCalls != nil {
		t.block.SystemCalls = append(t.block.SystemCalls, prevBlock.SystemCalls[:snap.systemCallsLen]...)
	}
	if snap.balanceChangesLen > 0 && prevBlock.BalanceChanges != nil {
		t.block.BalanceChanges = append(t.block.BalanceChanges, prevBlock.BalanceChanges[:snap.balanceChangesLen]...)
	}
	if snap.codeChangesLen > 0 && prevBlock.CodeChanges != nil {
		t.block.CodeChanges = append(t.block.CodeChanges, prevBlock.CodeChanges[:snap.codeChangesLen]...)
	}
	t.blockOrdinal.Restore(snap.ordinal)
}

// OnBlockEnd is called at the end of block processing
func (t *Tracer) OnBlockEnd(err error) {
	firehoseInfo("block ending (err=%v)", err)

	if err == nil {
		if t.config.BeforeBlockFlush != nil {
			t.config.BeforeBlockFlush(t.block)
		}

		// Reorder isolated transactions if needed
		if t.blockReorderOrdinal {
			t.reorderIsolatedTransactionsAndOrdinals()
		}

		// Validate state: Must be in block and not in transaction
		t.ensureInBlockAndNotInTrx()

		// Capture per-block output context BEFORE resetBlock clears flash state.
		out := &blockOutput{
			block:                  t.block,
			libNum:                 computeLibNum(t.block.Number, t.blockFinality),
			printedFlashBlockIndex: computePrintedFlashBlockIndex(t.flashBlockIndex, t.flashBlockIsFinal),
			partialIndex:           partialIndexOf(t.flashBlockIndex),
			lastPartial:            t.flashBlockIndex != nil && t.flashBlockIsFinal,
			startedAt:              t.blockStartedAt,
			firstSeenAt:            t.blockFirstSeenAt,
		}

		// Flush block to firehose
		if t.concurrentFlushQueue != nil {
			t.concurrentFlushQueue.Push(out)
		} else {
			t.writeBlock(out)
		}
	} else {
		// An error occurred, could have happened in transaction/call context
		// We must not check if in trx/call, only check in block
		t.ensureInBlock(0)

		// Discard any flash block snapshot for the failed block to avoid using
		// a corrupted partial state in the next iteration.
		if t.IsFlashBlock() {
			t.snapshotForNextFlashBlock = nil
		}
	}

	t.resetBlock()
	t.resetTransaction()

	firehoseInfo("block end")
}

// OnSkippedBlock is called for blocks that are skipped
func (t *Tracer) OnSkippedBlock(event BlockEvent) {
	// Validate we're not in a transaction (skipped blocks should never have transactions)
	if t.transaction != nil {
		t.panicInvalidState("OnSkippedBlock called while in transaction state - skipped blocks must have 0 transactions", 2)
	}

	// Trace the block as normal, the Firehose system will discard it if needed
	t.OnBlockStart(event)
	t.OnBlockEnd(nil)
}

// OnClose is called when the tracer is being shut down
func (t *Tracer) OnClose() {
	if t.concurrentFlushQueue != nil {
		t.concurrentFlushQueue.Close()
	}
}

// SnapshotFlashBlockForNextIteration captures the current state of the flash block
// at a specific point in processing (typically after regular transactions but before
// termination system calls). The snapshot records the lengths of all slices that may
// grow during the rest of block processing.
//
// When the next flash block iteration starts via OnBlockStart with a FlashBlock event,
// this snapshot is used to restore the block to the captured state, so that the next
// iteration inherits exactly the transactions and state changes up to the snapshot point.
//
// This method has no effect if the current block is not a flash block.
//
// Example usage (from chain-specific code in processor.go):
//
//	// After processing regular transactions, before EIP-6110/7002/7251 system calls:
//	tracer.SnapshotFlashBlockForNextIteration()
func (t *Tracer) SnapshotFlashBlockForNextIteration() {
	if !t.IsFlashBlock() {
		return
	}

	t.snapshotForNextFlashBlock = &flashBlockSnapshot{
		block:             t.block,
		txTracesLen:       len(t.block.TransactionTraces),
		systemCallsLen:    len(t.block.SystemCalls),
		balanceChangesLen: len(t.block.BalanceChanges),
		codeChangesLen:    len(t.block.CodeChanges),
		ordinal:           t.blockOrdinal.Peek(),
		flashIndex:        *t.flashBlockIndex,
	}

	firehoseInfo("flash block snapshot created (number=%d tx_count=%d system_calls=%d balance_changes=%d code_changes=%d flash_index=%d ordinal=%d)",
		t.block.Number,
		t.snapshotForNextFlashBlock.txTracesLen,
		t.snapshotForNextFlashBlock.systemCallsLen,
		t.snapshotForNextFlashBlock.balanceChangesLen,
		t.snapshotForNextFlashBlock.codeChangesLen,
		t.snapshotForNextFlashBlock.flashIndex,
		t.snapshotForNextFlashBlock.ordinal,
	)
}

// IsFlashBlock returns true if the current block is a flash block iteration.
func (t *Tracer) IsFlashBlock() bool {
	return t.flashBlockIndex != nil
}

// GetFlashBlockIndex returns the flash block index of the last flash block processed.
// Returns 0 when not currently in a flash block (check IsFlashBlock() first).
// The underlying index value persists across regular (non-flash) blocks until the
// next flash block validation in handleFlashBlockStart.
func (t *Tracer) GetFlashBlockIndex() uint64 {
	if t.flashBlockIndex == nil {
		return 0
	}
	return *t.flashBlockIndex
}

// HasFlashBlockSnapshot returns true if a flash block snapshot is available for the
// next flash block iteration.
func (t *Tracer) HasFlashBlockSnapshot() bool {
	return t.snapshotForNextFlashBlock != nil
}

// ============================================================================
// Helper methods for block data conversion
// ============================================================================

func (t *Tracer) newBlockHeaderFromBlockData(block BlockData) *pbeth.BlockHeader {
	header := &pbeth.BlockHeader{
		ParentHash:       block.ParentHash[:],
		UncleHash:        block.UncleHash[:],
		Coinbase:         block.Coinbase[:],
		StateRoot:        block.Root[:],
		TransactionsRoot: block.TxHash[:],
		ReceiptRoot:      block.ReceiptHash[:],
		LogsBloom:        block.Bloom,
		Difficulty:       bigIntToProtobuf(block.Difficulty),
		TotalDifficulty:  nil, // Set to nil for PoS blocks (will be properly implemented later)
		Number:           block.Number,
		GasLimit:         block.GasLimit,
		GasUsed:          block.GasUsed,
		Timestamp:        timestamppb.New(time.Unix(int64(block.Time), 0)),
		ExtraData:        block.Extra,
		MixHash:          block.MixDigest[:],
		Nonce:            block.Nonce,
		Hash:             block.Hash[:],
		SlotNumber:       block.SlotNumber,
	}

	// BaseFee uses the same conversion as other BigInt fields
	header.BaseFeePerGas = bigIntToProtobuf(block.BaseFee)

	// Special case: Difficulty must always be set, even for PoS (zero difficulty)
	// This matches the native tracer's behavior in firehose.go:2089-2091
	if header.Difficulty == nil {
		header.Difficulty = &pbeth.BigInt{Bytes: []byte{0}}
	}

	// EIP-4895: Shanghai withdrawals root
	if block.WithdrawalsRoot != nil {
		header.WithdrawalsRoot = (*block.WithdrawalsRoot)[:]
	}

	// EIP-4844: Cancun blob gas tracking
	if block.BlobGasUsed != nil {
		header.BlobGasUsed = block.BlobGasUsed
	}
	if block.ExcessBlobGas != nil {
		header.ExcessBlobGas = block.ExcessBlobGas
	}

	// EIP-4788: Cancun parent beacon root
	if block.ParentBeaconRoot != nil {
		header.ParentBeaconRoot = (*block.ParentBeaconRoot)[:]
	}

	// EIP-7685: Prague execution requests hash
	if block.RequestsHash != nil {
		header.RequestsHash = (*block.RequestsHash)[:]
	}

	// EIP-7928: Amsterdam block access list hash
	if block.BlockAccessListHash != nil {
		header.BlockAccessListHash = (*block.BlockAccessListHash)[:]
	}

	// Polygon-specific: Transaction dependency metadata
	if block.TxDependency != nil {
		header.TxDependency = pbeth.NewUint64NestedArray(block.TxDependency)
	}

	return header
}

func (t *Tracer) newBlockHeaderFromUncleData(uncle UncleData) *pbeth.BlockHeader {
	header := &pbeth.BlockHeader{
		ParentHash:       uncle.ParentHash[:],
		UncleHash:        uncle.UncleHash[:],
		Coinbase:         uncle.Coinbase[:],
		StateRoot:        uncle.Root[:],
		TransactionsRoot: uncle.TxHash[:],
		ReceiptRoot:      uncle.ReceiptHash[:],
		LogsBloom:        uncle.Bloom,
		Difficulty:       bigIntToProtobuf(uncle.Difficulty),
		TotalDifficulty:  nil, // Set to nil for consistency
		Number:           uncle.Number,
		GasLimit:         uncle.GasLimit,
		GasUsed:          uncle.GasUsed,
		Timestamp:        timestamppb.New(time.Unix(int64(uncle.Time), 0)),
		ExtraData:        uncle.Extra,
		MixHash:          uncle.MixDigest[:],
		Nonce:            uncle.Nonce,
		Hash:             uncle.Hash[:],
	}

	// BaseFee uses the same conversion as other BigInt fields
	header.BaseFeePerGas = bigIntToProtobuf(uncle.BaseFee)

	// Special case: Difficulty must always be set, even for PoS (zero difficulty)
	// This matches the native tracer's behavior in firehose.go:2089-2091
	if header.Difficulty == nil {
		header.Difficulty = &pbeth.BigInt{Bytes: []byte{0}}
	}

	return header
}

// reorderIsolatedTransactionsAndOrdinals reorders transactions and ordinals after parallel execution
func (t *Tracer) reorderIsolatedTransactionsAndOrdinals() {
	// TODO: Implement ordinal reordering for parallel execution
	// This is part of Phase 2.6 (Parallel Execution Model)
}

// ============================================================================
// Transaction Lifecycle Hooks
// ============================================================================

// OnTxStart is called at the beginning of transaction execution
// stateReader provides read-only access to blockchain state during transaction execution.
// Required for EIP-7702 delegation detection, CREATE address calculation, etc.
// Blockchain implementations must provide this (e.g., from EVM StateDB)
func (t *Tracer) OnTxStart(event TxEvent, stateReader StateReader) {
	firehoseInfo("trx start (hash=%x type=%d gas=%d isolated=%t)", event.Hash, event.Type, event.Gas, t.transactionIsolated)

	// Validate state: Must be in block, not in transaction, not in call
	t.ensureInBlockAndNotInTrxAndNotInCall()

	// Store state reader for this transaction
	t.transactionStateReader = stateReader

	// Compute effective gas price based on transaction type
	effectiveGasPrice := computeEffectiveGasPrice(event, t.blockBaseFee)

	// Create transaction trace
	trx := &pbeth.TransactionTrace{
		BeginOrdinal: t.blockOrdinal.Next(),
		Hash:         event.Hash[:],
		From:         event.From[:],
		Nonce:        event.Nonce,
		GasLimit:     event.Gas,
		GasPrice:     bigIntToProtobuf(effectiveGasPrice),
		Value:        bigIntToProtobuf(event.Value),
		Input:        event.Input,
		V:            event.V,
		R:            normalizeSignaturePoint(event.R[:]),
		S:            normalizeSignaturePoint(event.S[:]),
		Type:         pbeth.TransactionTrace_Type(event.Type),
	}

	// Set To address
	// For contract creation (event.To == nil), compute the contract address
	// using CREATE address derivation: keccak256(rlp([sender, nonce]))[12:]
	if event.To != nil {
		trx.To = event.To[:]
	} else {
		// Contract creation - compute address from sender and nonce
		// Get the sender's nonce at transaction start from the state reader
		senderNonce := stateReader.GetNonce(event.From)
		contractAddr := CreateAddress(event.From, senderNonce)
		trx.To = contractAddr[:]
	}

	// Set EIP-1559 fields (type 2, 3, 4)
	if event.MaxFeePerGas != nil {
		trx.MaxFeePerGas = bigIntToProtobuf(event.MaxFeePerGas)
	}
	if event.MaxPriorityFeePerGas != nil {
		trx.MaxPriorityFeePerGas = bigIntToProtobuf(event.MaxPriorityFeePerGas)
	}

	// Set access list (type 1, 2)
	if len(event.AccessList) > 0 {
		trx.AccessList = make([]*pbeth.AccessTuple, len(event.AccessList))
		for i, tuple := range event.AccessList {
			pbTuple := &pbeth.AccessTuple{
				Address: tuple.Address[:],
			}
			if len(tuple.StorageKeys) > 0 {
				pbTuple.StorageKeys = make([][]byte, len(tuple.StorageKeys))
				for j, key := range tuple.StorageKeys {
					pbTuple.StorageKeys[j] = key[:]
				}
			}
			trx.AccessList[i] = pbTuple
		}
	}

	// Set EIP-4844 blob fields (type 3)
	if event.BlobGasFeeCap != nil {
		trx.BlobGasFeeCap = bigIntToProtobuf(event.BlobGasFeeCap)
	}
	if len(event.BlobHashes) > 0 {
		trx.BlobHashes = make([][]byte, len(event.BlobHashes))
		for i, hash := range event.BlobHashes {
			trx.BlobHashes[i] = hash[:]
		}

		// Compute BlobGas: each blob consumes 131072 gas (DATA_GAS_PER_BLOB)
		const blobGasPerBlob = 131072 // 1 << 17
		blobGas := uint64(len(event.BlobHashes)) * blobGasPerBlob
		trx.BlobGas = &blobGas
	}

	// Set EIP-7702 set code authorization list (type 4)
	// Validate signatures and populate Authority field using chain-specific recovery
	if len(event.SetCodeAuthorizations) > 0 {
		// Use chain-specific recovery function, or default to standard Ethereum ECDSA recovery
		recoveryFunc := DefaultSetCodeAuthRecovery
		if t.chainConfig != nil && t.chainConfig.SetCodeAuthRecovery != nil {
			recoveryFunc = t.chainConfig.SetCodeAuthRecovery
		}

		trx.SetCodeAuthorizations = make([]*pbeth.SetCodeAuthorization, len(event.SetCodeAuthorizations))
		for i, auth := range event.SetCodeAuthorizations {
			// Convert ChainID from [32]byte to minimal bytes representation
			// (same as native tracer which uses authorization.ChainID.Bytes())
			chainID := new(big.Int).SetBytes(auth.ChainID[:])

			pbAuth := &pbeth.SetCodeAuthorization{
				ChainId: chainID.Bytes(),
				Address: auth.Address[:],
				Nonce:   auth.Nonce,
				V:       auth.V,
				R:       normalizeSignaturePoint(auth.R[:]),
				S:       normalizeSignaturePoint(auth.S[:]),
			}

			// Recover authority (signer address) from signature
			authority, err := recoveryFunc(
				auth.ChainID,
				auth.Address,
				auth.Nonce,
				auth.V,
				auth.R,
				auth.S,
			)
			if err != nil {
				// Signature recovery failed - mark as discarded
				// Authority remains nil
				pbAuth.Discarded = true
				firehoseDebug("failed to recover authority for SetCode authorization at index %d: %v", i, err)
			} else {
				// Signature is valid - populate authority
				pbAuth.Authority = authority[:]
				// Note: Discarded flag will be set later if no corresponding nonce change
			}

			trx.SetCodeAuthorizations[i] = pbAuth
		}
	}

	t.transaction = trx
}

// computeEffectiveGasPrice computes the effective gas price for a transaction
// following the same logic as go-ethereum's gasPrice function:
// - For legacy/access list transactions: use GasPrice
// - For EIP-1559 transactions (dynamic fee, blob, set code):
//   - If baseFee is nil: use MaxFeePerGas (GasFeeCap)
//   - If baseFee is set: use min(MaxPriorityFeePerGas + baseFee, MaxFeePerGas)
func computeEffectiveGasPrice(event TxEvent, baseFee *big.Int) *big.Int {
	switch event.Type {
	case 0, 1: // Legacy, AccessList
		return event.GasPrice

	case 2, 3, 4: // DynamicFee, Blob, SetCode
		// For EIP-1559 transactions, if baseFee is nil, use MaxFeePerGas
		if baseFee == nil {
			if event.MaxFeePerGas != nil {
				return event.MaxFeePerGas
			}
			// Fallback to GasPrice if MaxFeePerGas is not set
			return event.GasPrice
		}

		// Compute: min(MaxPriorityFeePerGas + baseFee, MaxFeePerGas)
		if event.MaxPriorityFeePerGas != nil && event.MaxFeePerGas != nil {
			effectivePrice := new(big.Int).Add(event.MaxPriorityFeePerGas, baseFee)
			if effectivePrice.Cmp(event.MaxFeePerGas) > 0 {
				return event.MaxFeePerGas
			}
			return effectivePrice
		}

		// Fallback to GasPrice if EIP-1559 fields are not set
		return event.GasPrice

	default:
		// Unknown type, use GasPrice
		return event.GasPrice
	}
}

// OnTxEnd is called at the end of transaction execution
func (t *Tracer) OnTxEnd(receipt *ReceiptData, err error) {
	firehoseInfo("trx ending (isolated=%t, err=%v)", t.transactionIsolated, err)

	// Validate state: Must be in block and in transaction
	t.ensureInBlockAndInTrx()

	if receipt == nil && t.config.DropTransactionsWithoutReceipt {
		firehoseInfo("trx dropped, it has no receipt (err=%v)", err)
		if t.transactionIsolated {
			t.transactionDropped = true
		} else {
			t.resetTransaction()
		}
		return
	}

	trxTrace := t.completeTransaction(receipt, err)

	// In isolated mode, store in transient storage for later merge
	if t.transactionIsolated {
		t.transactionTransient = trxTrace
		// Don't reset transaction in isolated mode - will be reset by coordinator
	} else {
		t.block.TransactionTraces = append(t.block.TransactionTraces, trxTrace)
		t.resetTransaction()
	}

	firehoseInfo("trx end")
}

// ============================================================================
// Parallel Execution Hooks
// ============================================================================

// OnTxSpawn creates a new isolated tracer for parallel transaction execution.
//
// This method MUST be called on the coordinator tracer (transactionIsolated = false).
// It returns a new isolated tracer that shares block-level state but has its own
// transaction/call state for concurrent execution.
//
// The isolated tracer will:
//   - Share read-only block state (block, chainConfig, blockBaseFee, etc.)
//   - Have its own transaction state (transaction, callStack, etc.)
//   - Use local ordinals starting from 0 (reordered on commit via OnTxCommit)
//   - Set transactionIsolated = true
//
// Example usage:
//
//	coordinator := NewTracer(config)
//	coordinator.OnBlockStart(blockEvent)
//
//	// Spawn isolated tracers for parallel execution
//	isolated0 := coordinator.OnTxSpawn(0)
//	isolated1 := coordinator.OnTxSpawn(1)
//
//	// Execute in parallel goroutines
//	go func() {
//	    isolated0.OnTxStart(tx0, stateReader)
//	    // ... trace transaction 0 ...
//	    isolated0.OnTxEnd(receipt0, nil)
//	}()
//
//	// Commit in original order
//	coordinator.OnTxCommit(isolated0)
//	coordinator.OnTxCommit(isolated1)
func (t *Tracer) OnTxSpawn(txIndex int) *Tracer {
	// Validate called on coordinator
	if t.transactionIsolated {
		t.panicInvalidState("OnTxSpawn must be called on coordinator tracer, not isolated tracer", 2)
	}

	t.ensureInBlock(0)

	firehoseInfo("spawning isolated tracer (tx_index=%d)", txIndex)

	isolated := t.newIsolatedTransactionTracer(fmt.Sprintf("isolated-%d", txIndex))

	firehoseInfo("spawned isolated tracer (tracer=%s)", isolated.tracerID)

	return isolated
}

// newIsolatedTransactionTracer creates an isolated tracer for parallel per-transaction execution.
// The isolated tracer shares block-level state but has its own transaction-specific state.
// Results are merged back to the coordinator via OnTxCommit.
func (t *Tracer) newIsolatedTransactionTracer(tracerID string) *Tracer {
	return &Tracer{
		// Shared global state (read-only from isolated tracer perspective)
		config:      t.config,
		chainConfig: t.chainConfig,
		initSent:    t.initSent,
		hasher:      sha3.NewLegacyKeccak256(),
		tracerID:    tracerID,

		// Shared block state (read-only from isolated tracer perspective)
		block:         t.block,
		blockBaseFee:  t.blockBaseFee,
		blockFinality: t.blockFinality,
		blockRules:    t.blockRules,

		// Isolated state (unique per isolated tracer)
		blockOrdinal:        &Ordinal{},
		transactionLogIndex: 0,
		transactionIsolated: true,

		// Fresh transaction/call state
		callStack:         NewCallStack(),
		deferredCallState: NewDeferredCallState(),

		// Link back to coordinator
		coordinator: t,
	}
}

// OnTxReset resets the isolated tracer's transaction and transient state.
//
// This method should be called on an isolated tracer when the execution engine
// needs to retry a transaction. It clears all transaction-specific state while
// preserving the shared block context.
//
// After calling OnTxReset, the isolated tracer can execute a new transaction
// via OnTxStart.
//
// This method MUST be called on an isolated tracer (transactionIsolated = true).
//
// Example usage:
//
//	isolated := coordinator.OnTxSpawn(0)
//	isolated.OnTxStart(tx0, stateReader)
//	// ... execution fails, need to retry ...
//	isolated.OnTxReset()
//	// Now can call OnTxStart again
//	isolated.OnTxStart(tx0Retry, stateReader)
func (t *Tracer) OnTxReset() {
	// Validate called on isolated tracer
	if !t.transactionIsolated {
		t.panicInvalidState("OnTxReset must be called on isolated tracer, not coordinator", 2)
	}

	firehoseDebug("resetting isolated tracer (tracer=%s)", t.tracerID)

	// Reset transaction state
	t.transaction = nil
	t.transactionStateReader = nil
	t.transactionLogIndex = 0

	// Reset transient state
	t.transactionTransient = nil
	t.transactionDropped = false

	// Reset call state
	t.callStack.Reset()
	t.deferredCallState.Reset()
	t.latestCallEnterSuicided = false
	t.latestCallEnterSuicidedDepth = 0

	// Reset ordinal counter (back to 0)
	t.blockOrdinal.Reset()

	firehoseDebug("reset complete (tracer=%s)", t.tracerID)
}

// OnTxCommit commits an isolated tracer's transaction to the coordinator.
//
// This method MUST be called on the coordinator tracer (transactionIsolated = false)
// with an isolated tracer as the parameter.
//
// The method:
//  1. Validates the isolated tracer has a completed transaction (transactionTransient != nil),
//     or returns without appending anything when that transaction was dropped for having no
//     receipt (Config.DropTransactionsWithoutReceipt)
//  2. Reorders all ordinals in the transaction relative to coordinator's current ordinal
//  3. Appends the transaction to the coordinator's block
//  4. Updates the coordinator's ordinal counter
//  5. Clears the isolated tracer's transient state
//
// This method is THREAD-SAFE and can be called concurrently from multiple goroutines.
// Commits are serialized internally using a mutex to ensure correct ordinal ordering.
//
// IMPORTANT: Commits should generally happen in the original transaction order to
// maintain block validity, even though the executions happened in parallel.
//
// Example usage:
//
//	// Execute transactions in parallel
//	var wg sync.WaitGroup
//	wg.Add(3)
//	go func() { defer wg.Done(); executeTransaction(isolated0) }()
//	go func() { defer wg.Done(); executeTransaction(isolated1) }()
//	go func() { defer wg.Done(); executeTransaction(isolated2) }()
//	wg.Wait()
//
//	// Commit in original order (0, 1, 2)
//	coordinator.OnTxCommit(isolated0) // ordinals 0-100
//	coordinator.OnTxCommit(isolated1) // ordinals 101-200
//	coordinator.OnTxCommit(isolated2) // ordinals 201-300
func (t *Tracer) OnTxCommit(isolatedTracer *Tracer) error {
	// Validate called on coordinator
	if t.transactionIsolated {
		return fmt.Errorf("OnTxCommit must be called on coordinator tracer, not isolated tracer")
	}

	// Validate parameter is isolated tracer
	if !isolatedTracer.transactionIsolated {
		return fmt.Errorf("OnTxCommit parameter must be an isolated tracer")
	}

	if isolatedTracer.transactionDropped {
		firehoseInfo("isolated transaction was dropped, nothing to commit (coordinator=%s, isolated=%s)",
			t.tracerID, isolatedTracer.tracerID)
		isolatedTracer.transactionDropped = false
		return nil
	}

	// Validate isolated tracer has completed transaction
	if isolatedTracer.transactionTransient == nil {
		return fmt.Errorf("isolated tracer has no transaction to commit (call OnTxEnd first)")
	}

	firehoseInfo("committing isolated transaction (coordinator=%s, isolated=%s)",
		t.tracerID, isolatedTracer.tracerID)

	// Serialize commits to ensure correct ordinal ordering
	t.commitMutex.Lock()
	defer t.commitMutex.Unlock()

	// Get base ordinal from coordinator
	baseOrdinal := t.blockOrdinal.Peek()

	// Reorder all ordinals in the isolated transaction
	endOrdinal := t.reorderTransactionOrdinals(isolatedTracer.transactionTransient, baseOrdinal)

	// Append to coordinator's block
	t.block.TransactionTraces = append(t.block.TransactionTraces, isolatedTracer.transactionTransient)

	// Update coordinator's ordinal counter
	t.blockOrdinal.Set(endOrdinal)

	// Clear isolated tracer's transient state
	isolatedTracer.transactionTransient = nil

	firehoseInfo("commit complete (coordinator=%s, new_ordinal=%d)",
		t.tracerID, endOrdinal)

	return nil
}

// completeTransaction finalizes a transaction trace with receipt data
func (t *Tracer) completeTransaction(receipt *ReceiptData, err error) *pbeth.TransactionTrace {
	firehoseInfo("completing transaction (call_count=%d)", len(t.transaction.Calls))

	if len(t.transaction.Calls) == 0 {
		if t.deferredCallState.HasCallOnlyChanges() {
			t.panicInvalidState("transaction emitted a log or storage change but has no root call to attach it to", 1)
		}

		// Bad block or misconfigured - terminate immediately
		t.transaction.EndOrdinal = t.blockOrdinal.Next()
		return t.transaction
	}

	// Sorting needs to happen first, before we populate the state reverted
	slices.SortFunc(t.transaction.Calls, func(i, j *pbeth.Call) int {
		return cmp.Compare(i.Index, j.Index)
	})

	// Get root call
	rootCall := t.transaction.Calls[0]

	// Discard SetCode authorizations that don't have corresponding nonce changes
	// (matching native tracer's discardUncommittedSetCodeAuthorization)
	// This MUST happen BEFORE deferred state is populated, since we need to check
	// the initial deferred state that was already transferred into the root call
	t.discardUncommittedSetCodeAuthorizations(rootCall)

	// Move any remaining deferred state to root call
	// (this includes state changes that occur after the root call ends)
	if !t.deferredCallState.IsEmpty() {
		if err := t.deferredCallState.MaybePopulateCallAndReset("root", rootCall); err != nil {
			panic(fmt.Sprintf("failed to populate deferred state on tx end: %v", err))
		}
	}

	// Must run once every storage change of the transaction is attached to its calls
	attachStorageSlotPreimages(t.transaction.Calls, t.transactionKeccakPreimages)
	t.transactionKeccakPreimages = nil

	// Populate receipt data BEFORE populateStateReverted
	// (matching native tracer order - receipt population before state reverted)
	if receipt != nil {
		t.transaction.Index = receipt.TransactionIndex
		t.transaction.GasUsed = receipt.GasUsed
		t.transaction.Receipt = t.newReceiptFromData(receipt)

		if receipt.Status == 1 {
			t.transaction.Status = pbeth.TransactionTraceStatus_SUCCEEDED
		} else {
			t.transaction.Status = pbeth.TransactionTraceStatus_FAILED
		}
	}

	// Check if root call reverted (overrides receipt status)
	if rootCall.StatusReverted {
		t.transaction.Status = pbeth.TransactionTraceStatus_REVERTED
	}

	// Copy root call's return data to transaction (matching native tracer line 852)
	// This is the return value from the top-level contract call
	t.transaction.ReturnData = rootCall.ReturnData

	// Populate state reverted flags (MUST happen AFTER receipt population)
	t.populateStateReverted()

	// Remove BlockIndex from logs in reverted calls
	// (matching native tracer's removeLogBlockIndexOnStateRevertedCalls)
	t.removeLogBlockIndexOnStateRevertedCalls()

	// Assign ordinals and indexes to receipt logs from call logs
	// (matching native tracer's assignOrdinalAndIndexToReceiptLogs)
	t.assignOrdinalAndIndexToReceiptLogs()

	// Set end ordinal
	t.transaction.EndOrdinal = t.blockOrdinal.Next()

	return t.transaction
}

func (t *Tracer) newReceiptFromData(receipt *ReceiptData) *pbeth.TransactionReceipt {
	r := &pbeth.TransactionReceipt{
		CumulativeGasUsed: receipt.CumulativeGasUsed,
		LogsBloom:         receipt.LogsBloom[:], // Logs bloom filter (256 bytes, computed by chain implementation)
		StateRoot:         receipt.StateRoot,    // State root (for genesis blocks and pre-Byzantium)
	}

	// Add EIP-4844 blob fields for blob transactions (type 3)
	if t.transaction.Type == pbeth.TransactionTrace_TRX_TYPE_BLOB {
		r.BlobGasUsed = &receipt.BlobGasUsed
		if receipt.BlobGasPrice != nil {
			r.BlobGasPrice = bigIntToProtobuf(receipt.BlobGasPrice)
		}
	}

	// Add logs
	for _, log := range receipt.Logs {
		pbLog := &pbeth.Log{
			Address:    log.Address[:],
			Data:       log.Data,
			BlockIndex: log.BlockIndex, // Use BlockIndex from receipt data (prepopulated by chain implementation)
		}
		for _, topic := range log.Topics {
			pbLog.Topics = append(pbLog.Topics, topic[:])
		}
		r.Logs = append(r.Logs, pbLog)
	}

	return r
}

// removeLogBlockIndexOnStateRevertedCalls removes BlockIndex from logs in reverted calls
// This matches the native tracer's removeLogBlockIndexOnStateRevertedCalls function
// Logs in reverted calls should have BlockIndex set to 0 since they don't make it into the final state
func (t *Tracer) removeLogBlockIndexOnStateRevertedCalls() {
	for _, call := range t.transaction.Calls {
		if call.StateReverted {
			for _, log := range call.Logs {
				if t.isNeverRevertedLog(log) {
					continue
				}
				log.BlockIndex = 0
			}
		}
	}
}

// assignOrdinalAndIndexToReceiptLogs copies ordinals and indexes from call logs to receipt logs
// This matches the native tracer's assignOrdinalAndIndexToReceiptLogs function
func (t *Tracer) assignOrdinalAndIndexToReceiptLogs() {
	// Collect all logs from non-reverted calls, plus never reverted logs of reverted calls
	var callLogs []*pbeth.Log
	for _, call := range t.transaction.Calls {
		if call.StateReverted {
			if t.config.IsNeverRevertedLog != nil {
				for _, log := range call.Logs {
					if t.config.IsNeverRevertedLog(log) {
						callLogs = append(callLogs, log)
					}
				}
			}
			continue
		}
		callLogs = append(callLogs, call.Logs...)
	}

	// Sort call logs by ordinal to ensure correct ordering
	slices.SortFunc(callLogs, func(i, j *pbeth.Log) int {
		return cmp.Compare(i.Ordinal, j.Ordinal)
	})

	// Get receipt logs
	var receiptLogs []*pbeth.Log
	if t.transaction.Receipt != nil {
		receiptLogs = t.transaction.Receipt.Logs
	}

	// Validate counts match
	if len(callLogs) != len(receiptLogs) {
		panic(fmt.Errorf(
			"mismatch between call logs and receipt logs: transaction has %d call logs but %d receipt logs",
			len(callLogs),
			len(receiptLogs),
		))
	}

	// Copy ordinal and index from call logs to receipt logs
	// Match native tracer behavior: Only assign Ordinal and Index, NOT BlockIndex
	// BlockIndex is prepopulated in receipt logs by the chain implementation (like go-ethereum does)
	// Validate that BlockIndex matches between call logs and receipt logs
	for i := 0; i < len(callLogs); i++ {
		callLog := callLogs[i]
		receiptLog := receiptLogs[i]

		// Validate BlockIndex matches (like native tracer does)
		if callLog.BlockIndex != receiptLog.BlockIndex {
			t.panicInvalidState(fmt.Sprintf(
				"mismatch between call log and receipt log BlockIndex at index %d: call log has %d but receipt log has %d",
				i, callLog.BlockIndex, receiptLog.BlockIndex,
			), 2)
		}

		// Assign ordinal and index (matching native tracer behavior)
		receiptLog.Ordinal = callLog.Ordinal
		receiptLog.Index = callLog.Index
	}
}

func (t *Tracer) isNeverRevertedLog(log *pbeth.Log) bool {
	return t.config.IsNeverRevertedLog != nil && t.config.IsNeverRevertedLog(log)
}

// populateStateReverted walks the call tree and marks reverted state
func (t *Tracer) populateStateReverted() {
	// Match native tracer logic: StateReverted is set if parent is reverted OR call failed
	// Calls are ordered by index, so we see parents before children
	calls := t.transaction.Calls
	for _, call := range calls {
		var parent *pbeth.Call
		if call.ParentIndex > 0 {
			parent = calls[call.ParentIndex-1]
		}

		call.StateReverted = (parent != nil && parent.StateReverted) || call.StatusFailed
	}
}

// discardUncommittedSetCodeAuthorizations marks SetCode authorizations as discarded
// if they don't have a corresponding nonce change in the root call.
//
// Per EIP-7702, when an authorization is applied, the authorizer's nonce is incremented.
// If we don't see this nonce change, it means the authorization was not actually applied
// (e.g., wrong nonce, already used, validation failed in EVM, etc.)
//
// Matches native tracer behavior in firehose.go:883-914
func (t *Tracer) discardUncommittedSetCodeAuthorizations(rootCall *pbeth.Call) {
	if len(t.transaction.SetCodeAuthorizations) == 0 {
		return
	}

	// Build a map to track which nonce changes we've used
	// (each nonce change can only match one authorization)
	usedNonceChange := make(map[int]bool)

	// Helper to find a matching nonce change for an authorization
	findNonceChange := func(forAddress []byte, nonce uint64) *pbeth.NonceChange {
		for i, change := range rootCall.NonceChanges {
			if change.OldValue == nonce &&
				change.NewValue == nonce+1 &&
				bytes.Equal(change.Address, forAddress) &&
				!usedNonceChange[i] {
				usedNonceChange[i] = true
				return change
			}
		}
		return nil
	}

	// Check each authorization for a matching nonce change
	for _, auth := range t.transaction.SetCodeAuthorizations {
		if len(auth.Authority) == 0 {
			// No authority (signature recovery failed) - already marked as discarded
			auth.Discarded = true
			continue
		}

		// Look for nonce change matching this authorization
		if findNonceChange(auth.Authority, auth.Nonce) == nil {
			// No matching nonce change found - authorization was not applied
			firehoseDebug("discarded SetCode authorization: no matching nonce change (authority=%x nonce=%d)",
				auth.Authority, auth.Nonce)
			auth.Discarded = true
		}
	}
}

// ============================================================================
// Call Lifecycle Hooks
// ============================================================================

// OnCallEnter is called when entering a call
func (t *Tracer) OnCallEnter(depth int, typ byte, from, to [20]byte, input []byte, gas uint64, value *big.Int) {
	firehoseTrace("call enter (depth=%d type=%d from=%s to=%s value=%d gas=%d input=%s)",
		depth, typ, shortAddressView(&from), shortAddressView(&to),
		value, gas, inputView(input))

	// Handle SELFDESTRUCT specially (matching native tracer behavior in firehose.go:1016-1047)
	// SELFDESTRUCT is not recorded as a call, it just sets a flag for OnCallExit to skip
	if CallType(typ) == CallTypeSelfDestruct {
		// Set flag to indicate suicide happened (matching firehose.go:1040-1041)
		// The next OnCallExit must be ignored, this variable will make it skip processing
		t.latestCallEnterSuicided = true
		t.latestCallEnterSuicidedDepth = depth // Store depth for native validator

		// Don't create a new call for SELFDESTRUCT (matching firehose.go:1038)
		// Note: The actual call.Suicide marking happens in OnOpcode (firehose.go:1193)
		// but since we don't have OnOpcode in tests, we'll handle it in the test helper
		firehoseTrace("SELFDESTRUCT opcode: set latestCallEnterSuicided flag (depth=%d), not creating new call", depth)
		return
	}

	// Internal calls past the transaction's input limit record only their selector, see
	// call_data_limit.go. The root call, the one entered while no call is active, is never truncated.
	recordedInput := input
	if t.callStack.Peek() != nil {
		if t.transactionCallInputBytes > MaxCallInputBytesPerTx {
			recordedInput = t.truncatedCallInput(input)
		}
		t.transactionCallInputBytes += len(input)
	}

	call := &pbeth.Call{
		// Index, Depth, and ParentIndex are set by callStack.Push()
		CallType:       t.callTypeToProto(CallType(typ)),
		Caller:         from[:],
		Address:        to[:],
		Value:          bigIntToProtobuf(value), // Use bigIntToProtobuf to handle nil values
		GasLimit:       gas,
		GasConsumed:    0,
		Input:          bytes.Clone(recordedInput), // Clone to prevent data races if input is mutated later
		InputTruncated: len(recordedInput) < len(input),
		BeginOrdinal:   t.blockOrdinal.Next(),
		// ExecutedCode is set in OnOpcode (matches native tracer behavior)
	}

	// Validate call type (matching native tracer validation)
	// Only valid call types should reach here: CALL, CALLCODE, DELEGATECALL, STATICCALL, CREATE, CREATE2
	// SELFDESTRUCT is already handled above and returns early
	if call.CallType == pbeth.CallType_UNSPECIFIED {
		t.panicInvalidState(fmt.Sprintf("unexpected call type UNSPECIFIED (opcode=%d), only call-related opcodes (CALL, CREATE, CREATE2, STATIC, DELEGATECALL, CALLCODE) are accepted", typ), 2)
	}

	// Handle DELEGATECALL code address
	// Note: CodeAddress field may not exist in all protobuf versions
	// if typ == byte(CallTypeDelegateCall) && codeAddress != nil {
	// 	call.CodeAddress = codeAddress[:]
	// }

	// EIP-7702: Detect delegation designators in account code (Prague fork)
	// Check if account code contains delegation bytecode (0xef0100 + address)
	if t.blockRules.IsPrague && !t.inSystemCall && !t.blockIsGenesis && call.CallType != pbeth.CallType_CREATE {
		// Get code from state reader if available
		if t.transactionStateReader != nil {
			code := t.transactionStateReader.GetCode(to)
			if len(code) != 0 {
				// ParseDelegation returns (address, true) if valid delegation
				if target, ok := parseDelegation(code); ok {
					firehoseDebug("call resolved delegation (from=%s, delegates_to=%s)", from, target)
					call.AddressDelegatesTo = target[:]
				}
			}
		}
	}

	// Move deferred state to this call if it's the first call
	if depth == 0 {
		if err := t.deferredCallState.MaybePopulateCallAndReset("enter", call); err != nil {
			panic(fmt.Sprintf("failed to populate deferred state on call enter: %v", err))
		}
	}

	// Don't append to transaction here - will be appended in OnCallExit
	t.callStack.Push(call)
}

// truncatedCallInput returns the recorded part of an internal call input once the transaction's
// earlier internal calls have passed more than [MaxCallInputBytesPerTx] of input. Logs the first
// time per transaction.
func (t *Tracer) truncatedCallInput(input []byte) []byte {
	if !t.transactionCallInputTruncationLogged {
		t.transactionCallInputTruncationLogged = true
		firehoseWarn("internal calls passed more input than the per-transaction limit, recording only the selector of later call inputs (block=%d transaction=%s limit=%d)",
			t.currentBlockNumber(), t.currentTransactionHash(), MaxCallInputBytesPerTx)
	}

	return selectorOf(input)
}

// truncatedReturnData returns the recorded part of an internal call's return data once the
// transaction's earlier internal calls have returned more than [MaxReturnDataBytesPerTx]:
// nothing. Logs the first time per transaction.
func (t *Tracer) truncatedReturnData(output []byte) []byte {
	if !t.transactionReturnDataTruncationLogged {
		t.transactionReturnDataTruncationLogged = true
		firehoseWarn("internal calls returned more data than the per-transaction limit, leaving out the return data of later calls (block=%d transaction=%s limit=%d)",
			t.currentBlockNumber(), t.currentTransactionHash(), MaxReturnDataBytesPerTx)
	}

	return output[:0]
}

func (t *Tracer) currentBlockNumber() uint64 {
	if t.block == nil {
		return 0
	}

	return t.block.Number
}

// currentTransactionHash returns the hex hash of the transaction being traced, empty for a
// system call.
func (t *Tracer) currentTransactionHash() string {
	if t.transaction == nil {
		return ""
	}

	return hex.EncodeToString(t.transaction.Hash)
}

// OnCallExit is called when exiting a call
// depth is the call depth (0 = root call, 1 = first nested call, etc.)
func (t *Tracer) OnCallExit(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
	// Handle SELFDESTRUCT exit (matching native tracer firehose.go:1420-1429)
	// Geth native tracer calls OnEnter(SELFDESTRUCT)/OnExit(), but we don't create a call for it
	// We must skip this OnExit call because we didn't push it on our CallStack
	if t.latestCallEnterSuicided {
		firehoseTrace("skipping OnCallExit for SELFDESTRUCT opcode (latestCallEnterSuicided=true, depth=%d)", depth)
		t.latestCallEnterSuicided = false
		return
	}

	// Ensure we're in a valid state (matching native tracer line 1431)
	t.ensureInBlockAndInTrxAndInCall()

	// Pop call from stack (matching native tracer line 1433)
	call := t.callStack.Pop()

	firehoseTrace("call exit (depth=%d gas_used=%d err=%s output=%s)",
		call.Depth, gasUsed, errorView(err), outputView(output))

	// Set gas consumed (matching native tracer line 1434)
	call.GasConsumed = gasUsed

	// For CREATE calls, don't set return data (matching native tracer line 1437)
	if call.CallType != pbeth.CallType_CREATE {
		// Internal calls past the transaction's return data limit record none, see
		// call_data_limit.go. The root call is never truncated.
		recordedOutput := output
		if call.Depth > 0 {
			if t.transactionReturnDataBytes > MaxReturnDataBytesPerTx {
				recordedOutput = t.truncatedReturnData(output)
			}
			t.transactionReturnDataBytes += len(output)
		}

		call.ReturnData = bytes.Clone(recordedOutput)
		call.ReturnDataTruncated = len(recordedOutput) < len(output)
	}

	// Handle errors (matching native tracer line 1441)
	if reverted {
		failureReason := ""
		if err != nil {
			failureReason = err.Error()
		}

		call.FailureReason = failureReason
		call.StatusFailed = true

		// Match native tracer logic from firehose.go line 1452:
		// We also treat ErrInsufficientBalance and ErrDepth as reverted in Firehose model
		// because they do not cost any gas.
		call.StatusReverted = errorIsString(err, TextExecutionRevertedErr) ||
			errorIsString(err, TextInsufficientBalanceTransferErr) ||
			errorIsString(err, TextMaxCallDepthErr)
	}

	// Set EndOrdinal (matching native tracer line 1469)
	call.EndOrdinal = t.blockOrdinal.Next()

	// Append to transaction calls (matching native tracer line 1472)
	t.transaction.Calls = append(t.transaction.Calls, call)
}

func (t *Tracer) callTypeToProto(ct CallType) pbeth.CallType {
	switch ct {
	case CallTypeCall:
		return pbeth.CallType_CALL
	case CallTypeCallCode:
		return pbeth.CallType_CALLCODE
	case CallTypeDelegateCall:
		return pbeth.CallType_DELEGATE
	case CallTypeStaticCall:
		return pbeth.CallType_STATIC
	case CallTypeCreate:
		return pbeth.CallType_CREATE
	case CallTypeCreate2:
		return pbeth.CallType_CREATE // CREATE2 may not be in protobuf, use CREATE
	case CallTypeSelfDestruct:
		return pbeth.CallType_UNSPECIFIED // SELFDESTRUCT may not be a call type
	default:
		return pbeth.CallType_UNSPECIFIED
	}
}

// ============================================================================
// State Change Hooks
// ============================================================================

// OnBalanceChange is called when an account balance changes
// Note: reason is pbeth.BalanceChange_Reason - the chain implementation converts from go-ethereum types
func (t *Tracer) OnBalanceChange(addr [20]byte, oldBalance, newBalance *big.Int, reason pbeth.BalanceChange_Reason) {
	firehoseTrace("balance changed (address=%s before=%d after=%d reason=%s)",
		shortAddressView(&addr), oldBalance, newBalance, reason)

	// Ignore unspecified reasons
	if reason == pbeth.BalanceChange_REASON_UNKNOWN {
		return
	}

	// Skip no-op changes where old and new balances are equal
	if bigIntEqual(oldBalance, newBalance) {
		return
	}

	t.ensureInBlockOrTrx()

	change := &pbeth.BalanceChange{
		Ordinal:  t.blockOrdinal.Next(),
		Address:  addr[:],
		OldValue: bigIntToProtobuf(oldBalance),
		NewValue: bigIntToProtobuf(newBalance),
		Reason:   reason,
	}

	// In transaction context - attach to call or defer
	if t.transaction != nil {
		activeCall := t.callStack.Peek()

		// Initial transfer happens before call starts - defer it
		if activeCall == nil {
			t.deferredCallState.AddBalanceChange(change)
			return
		}

		activeCall.BalanceChanges = append(activeCall.BalanceChanges, change)
	} else {
		// Block-level balance change (e.g., block rewards, withdrawals)
		t.block.BalanceChanges = append(t.block.BalanceChanges, change)
	}
}

// OnNonceChange is called when an account nonce changes
func (t *Tracer) OnNonceChange(addr [20]byte, oldNonce, newNonce uint64) {
	firehoseDebug("nonce changed (address=%s prev_nonce=%d new_nonce=%d)",
		shortAddressView(&addr), oldNonce, newNonce)

	if oldNonce == newNonce {
		return
	}

	t.ensureInBlockAndInTrx()

	activeCall := t.callStack.Peek()
	change := &pbeth.NonceChange{
		Address:  addr[:],
		OldValue: oldNonce,
		NewValue: newNonce,
		Ordinal:  t.blockOrdinal.Next(),
	}

	// Initial nonce change happens before call starts - defer it
	if activeCall == nil {
		t.deferredCallState.AddNonceChange(change)
		return
	}

	activeCall.NonceChanges = append(activeCall.NonceChanges, change)
}

// OnCodeChange is called when contract code changes
// Note: Includes code hashes for proper tracking
func (t *Tracer) OnCodeChange(addr [20]byte, prevCodeHash, newCodeHash [32]byte, oldCode, newCode []byte) {
	firehoseDebug("code changed (address=%s prev_hash=%x new_hash=%x)",
		shortAddressView(&addr), prevCodeHash, newCodeHash)

	if prevCodeHash == newCodeHash {
		return
	}

	t.ensureInBlockOrTrx()

	// In transaction context - attach to call or defer
	if t.transaction != nil {
		activeCall := t.callStack.Peek()

		// Code change before call starts (e.g., EIP-7702 SetCode) - defer it
		if activeCall == nil {
			t.deferredCallState.AddCodeChange(t.newCodeChange(addr, prevCodeHash, oldCode, newCodeHash, newCode))
			return
		}

		// Ignore code changes from suicide if there was previous code
		// Geth 1.14.12+ emits code change on suicide, but we ignore it for consistency
		// Exception: suicide in constructor (no previous code) is still tracked
		if activeCall.Suicide && len(oldCode) > 0 && len(newCode) == 0 {
			firehoseDebug("ignoring code change due to suicide (prev: %x (%d), new: %x (%d))",
				prevCodeHash, len(oldCode), newCodeHash, len(newCode))
			return
		}

		activeCall.CodeChanges = append(activeCall.CodeChanges, t.newCodeChange(addr, prevCodeHash, oldCode, newCodeHash, newCode))
	} else {
		// Block-level code change
		t.block.CodeChanges = append(t.block.CodeChanges, t.newCodeChange(addr, prevCodeHash, oldCode, newCodeHash, newCode))
	}
}

func (t *Tracer) newCodeChange(addr [20]byte, prevCodeHash [32]byte, oldCode []byte, newCodeHash [32]byte, newCode []byte) *pbeth.CodeChange {
	return &pbeth.CodeChange{
		Address: addr[:],
		OldHash: prevCodeHash[:],
		OldCode: oldCode,
		NewHash: newCodeHash[:],
		NewCode: newCode,
		Ordinal: t.blockOrdinal.Next(),
	}
}

// OnStorageChange is called when contract storage changes
func (t *Tracer) OnStorageChange(addr [20]byte, slot, oldValue, newValue [32]byte) {
	firehoseTrace("storage changed (address=%s key=%x, before=%x after=%x)",
		shortAddressView(&addr), slot, oldValue, newValue)

	if oldValue == newValue {
		return
	}

	t.ensureInBlockAndInTrx()

	change := &pbeth.StorageChange{
		Address:  addr[:],
		Key:      slot[:],
		OldValue: oldValue[:],
		NewValue: newValue[:],
		Ordinal:  t.blockOrdinal.Next(),
	}

	// A storage change made while no call is active (e.g. Arbitrum's ArbOS writes around
	// the EVM call) is attached to the transaction's root call.
	activeCall := t.callStack.Peek()
	if activeCall == nil {
		t.deferredCallState.AddStorageChange(change)
		return
	}

	activeCall.StorageChanges = append(activeCall.StorageChanges, change)
}

// ============================================================================
// Other Hooks
// ============================================================================

// OnLog is called when a log event is emitted
// Note: blockIndex comes from the log itself (from go-ethereum types.Log.Index)
//
// A log emitted while no call is active (e.g. Polygon's fee transfer log emitted after
// the root call ends) is attached to the transaction's root call.
func (t *Tracer) OnLog(addr [20]byte, topics [][32]byte, data []byte, blockIndex uint32) {
	t.ensureInBlockAndInTrx()

	pbLog := &pbeth.Log{
		Address:    addr[:],
		Data:       data,
		Index:      t.transactionLogIndex,
		BlockIndex: blockIndex,
		Ordinal:    t.blockOrdinal.Next(),
	}

	for _, topic := range topics {
		pbLog.Topics = append(pbLog.Topics, topic[:])
	}

	activeCall := t.callStack.Peek()
	if activeCall == nil {
		firehoseTrace("adding log to deferred call state (address=%s)", shortAddressView(&addr))
		t.deferredCallState.AddLog(pbLog)
	} else {
		firehoseTrace("adding log to call (address=%s call=%d [has already %d logs])",
			shortAddressView(&addr), activeCall.Index, len(activeCall.Logs))
		activeCall.Logs = append(activeCall.Logs, pbLog)
	}

	t.transactionLogIndex++
}

// ============================================================================
// Optional/Chain-Specific Hooks
// ============================================================================

// OnSystemCallStart is called when a system call starts (chain-specific)
// Matches native tracer behavior in firehose.go:676-682
//
// A system call can start while a transaction is being traced (e.g. Arbitrum runs one within
// its internal transaction), the transaction is then set aside and restored when the system
// call ends.
func (t *Tracer) OnSystemCallStart() {
	firehoseInfo("system call start")
	t.ensureInBlock(1)

	if t.transaction != nil {
		if t.inSystemCall {
			t.panicInvalidState("a system call started while already in a system call", 1)
		}

		t.interruptTransaction()
	}

	t.inSystemCall = true
	t.transaction = &pbeth.TransactionTrace{}
}

// OnSystemCallEnd is called when a system call ends (chain-specific)
// Matches native tracer behavior in firehose.go:684-691
func (t *Tracer) OnSystemCallEnd() {
	firehoseInfo("system call end")
	t.ensureInBlockAndInTrx()
	t.ensureInSystemCall()

	if t.deferredCallState.HasCallOnlyChanges() {
		t.panicInvalidState("system call emitted a log or storage change while no call was active, there is no root call to attach it to", 1)
	}

	attachStorageSlotPreimages(t.transaction.Calls, t.transactionKeccakPreimages)

	// Move any calls created during system call to block's system calls list
	// (matching native tracer line 688)
	t.block.SystemCalls = append(t.block.SystemCalls, t.transaction.Calls...)

	t.resetTransaction()

	if t.interruptedTransaction != nil {
		t.resumeTransaction()
	}
}

// interruptedTransactionState is the state of a transaction set aside while a system call
// started within it is traced.
type interruptedTransactionState struct {
	transaction                  *pbeth.TransactionTrace
	transactionLogIndex          uint32
	transactionStateReader       StateReader
	transactionKeccakPreimages   []recordedPreimage
	callInputBytes               int
	returnDataBytes              int
	callInputTruncationLogged    bool
	returnDataTruncationLogged   bool
	callStack                    *CallStack
	deferredCallState            *DeferredCallState
	latestCallEnterSuicided      bool
	latestCallEnterSuicidedDepth int
}

func (t *Tracer) interruptTransaction() {
	firehoseDebug("interrupting transaction for a system call")

	t.interruptedTransaction = &interruptedTransactionState{
		transaction:                  t.transaction,
		transactionLogIndex:          t.transactionLogIndex,
		transactionStateReader:       t.transactionStateReader,
		transactionKeccakPreimages:   t.transactionKeccakPreimages,
		callInputBytes:               t.transactionCallInputBytes,
		returnDataBytes:              t.transactionReturnDataBytes,
		callInputTruncationLogged:    t.transactionCallInputTruncationLogged,
		returnDataTruncationLogged:   t.transactionReturnDataTruncationLogged,
		callStack:                    t.callStack,
		deferredCallState:            t.deferredCallState,
		latestCallEnterSuicided:      t.latestCallEnterSuicided,
		latestCallEnterSuicidedDepth: t.latestCallEnterSuicidedDepth,
	}

	t.callStack = NewCallStack()
	t.deferredCallState = NewDeferredCallState()
	t.resetTransaction()
}

func (t *Tracer) resumeTransaction() {
	firehoseDebug("resuming transaction interrupted by a system call")

	s := t.interruptedTransaction
	t.interruptedTransaction = nil

	t.transaction = s.transaction
	t.transactionLogIndex = s.transactionLogIndex
	t.transactionStateReader = s.transactionStateReader
	t.transactionKeccakPreimages = s.transactionKeccakPreimages
	t.transactionCallInputBytes = s.callInputBytes
	t.transactionReturnDataBytes = s.returnDataBytes
	t.transactionCallInputTruncationLogged = s.callInputTruncationLogged
	t.transactionReturnDataTruncationLogged = s.returnDataTruncationLogged
	t.callStack = s.callStack
	t.deferredCallState = s.deferredCallState
	t.latestCallEnterSuicided = s.latestCallEnterSuicided
	t.latestCallEnterSuicidedDepth = s.latestCallEnterSuicidedDepth
}

// OnOpcode is called for each opcode (optional, for detailed tracing)
func (t *Tracer) OnOpcode(pc uint64, op byte, gas, cost uint64, rData []byte, depth int, err error) {
	firehoseTraceFull("on opcode (op=%s gas=%d cost=%d err=%s)", opCodeView(op), gas, cost, errorView(err))

	activeCall := t.callStack.Peek()
	if activeCall == nil {
		return
	}

	// Set ExecutedCode to true
	activeCall.ExecutedCode = true

	// The rest of the logic expects that a call succeeded, nothing to do more here if the interpreter failed on this OpCode
	if err != nil {
		return
	}

	// Mark SELFDESTRUCT opcode (matching native tracer firehose.go:1193)
	if op == 0xff { // SELFDESTRUCT opcode
		activeCall.Suicide = true
	}
}

// OnKeccakPreimage is called when a keccak256 preimage is available
// This is typically called during KECCAK256 opcode execution
// The preimage is the input data that was used to produce the given keccak hash
//
// Only preimages that explain a storage slot written by the transaction end up in
// `Call.KeccakPreimages`, see attachStorageSlotPreimages.
func (t *Tracer) OnKeccakPreimage(hash [32]byte, preimage []byte) {
	t.ensureInBlockAndInTrxAndInCall()

	firehoseTrace("keccak preimage (hash=%x preimage_len=%d)", hash, len(preimage))

	if len(preimage) > maxKeccakPreimageSize {
		return
	}

	// `preimage` points into EVM memory, which later opcodes overwrite, so it's copied
	t.transactionKeccakPreimages = append(t.transactionKeccakPreimages, recordedPreimage{
		callIndex: t.callStack.Peek().Index,
		hash:      hash,
		preimage:  bytes.Clone(preimage),
	})
}

// OnOpcodeFault is called when an opcode execution fails
// This is called for opcodes that fault during execution (like invalid opcode, stack underflow, etc.)
// The actual failure handling happens in OnCallExit when err != nil
func (t *Tracer) OnOpcodeFault(pc uint64, op byte, gas, cost uint64, depth int, err error) {
	firehoseDebug("on opcode fault (op=%s gas=%d cost=%d err=%s)", opCodeView(op), gas, cost, errorView(err))

	call := t.callStack.Peek()
	if call == nil {
		return
	}

	// Set ExecutedCode to true (matches native tracer behavior in captureInterpreterStep)
	// Even faulted opcodes count as executed code
	call.ExecutedCode = true
}

// ============================================================================
// Isolated Transaction Support (for Parallel Execution)
// ============================================================================

// addIsolatedTransaction merges an isolated transaction trace back to the coordinator
func (t *Tracer) addIsolatedTransaction(isolatedTrace *pbeth.TransactionTrace) {
	baseOrdinal := t.blockOrdinal.Peek()
	t.blockOrdinal.Set(t.reorderTraceOrdinals(isolatedTrace, baseOrdinal))
	t.block.TransactionTraces = append(t.block.TransactionTraces, isolatedTrace)
}

// addIsolatedSystemCalls merges isolated system calls back to the coordinator
func (t *Tracer) addIsolatedSystemCalls(isolatedCalls []*pbeth.Call) {
	baseOrdinal := t.blockOrdinal.Peek()
	endOrdinal := baseOrdinal

	for _, call := range isolatedCalls {
		endOrdinal = t.reorderCallOrdinals(call, baseOrdinal)
	}

	t.blockOrdinal.Set(endOrdinal)
	t.block.SystemCalls = append(t.block.SystemCalls, isolatedCalls...)
}

// reorderTraceOrdinals recursively adjusts ordinals in a transaction trace
func (t *Tracer) reorderTraceOrdinals(trace *pbeth.TransactionTrace, baseOrdinal uint64) uint64 {
	trace.BeginOrdinal += baseOrdinal

	for _, call := range trace.Calls {
		baseOrdinal = t.reorderCallOrdinals(call, baseOrdinal)
	}

	trace.EndOrdinal += baseOrdinal
	return trace.EndOrdinal
}

// reorderCallOrdinals recursively adjusts ordinals in a call and its children
func (t *Tracer) reorderCallOrdinals(call *pbeth.Call, ordinalBase uint64) uint64 {
	call.BeginOrdinal += ordinalBase

	// Reorder all state changes
	for _, change := range call.BalanceChanges {
		change.Ordinal += ordinalBase
	}
	for _, change := range call.NonceChanges {
		change.Ordinal += ordinalBase
	}
	for _, change := range call.CodeChanges {
		change.Ordinal += ordinalBase
	}
	for _, change := range call.StorageChanges {
		change.Ordinal += ordinalBase
	}
	for _, log := range call.Logs {
		log.Ordinal += ordinalBase
	}

	call.EndOrdinal += ordinalBase
	return call.EndOrdinal
}

// ============================================================================
// State Validation Methods
// ============================================================================

// ensureBlockChainInit checks that OnBlockchainInit was called
func (t *Tracer) ensureBlockChainInit() {
	if t.chainConfig == nil {
		t.panicInvalidState("the OnBlockchainInit hook should have been called at this point", 2)
	}
}

// ensureInBlock checks that we're currently processing a block
func (t *Tracer) ensureInBlock(callerSkip int) {
	if t.block == nil {
		t.panicInvalidState("caller expected to be in block state but we were not, this is a bug", callerSkip+1)
	}

	if t.chainConfig == nil {
		t.panicInvalidState("the OnBlockchainInit hook should have been called at this point", callerSkip+1)
	}
}

// ensureNotInBlock checks that we're not in a block
func (t *Tracer) ensureNotInBlock(callerSkip int) {
	if t.block != nil {
		t.panicInvalidState("caller expected to not be in block state but we were, this is a bug", callerSkip+1)
	}
}

// ensureInBlockAndInTrx checks that we're in a block and transaction
func (t *Tracer) ensureInBlockAndInTrx() {
	t.ensureInBlock(2)

	if t.transaction == nil {
		t.panicInvalidState("caller expected to be in transaction state but we were not, this is a bug", 2)
	}
}

// ensureInBlockAndNotInTrx checks that we're in a block but not in a transaction
func (t *Tracer) ensureInBlockAndNotInTrx() {
	t.ensureInBlock(2)

	if t.transaction != nil {
		t.panicInvalidState("caller expected to not be in transaction state but we were, this is a bug", 2)
	}
}

// ensureInBlockAndNotInTrxAndNotInCall checks state for starting a new transaction
func (t *Tracer) ensureInBlockAndNotInTrxAndNotInCall() {
	t.ensureInBlock(2)

	if t.transaction != nil {
		t.panicInvalidState("caller expected to not be in transaction state but we were, this is a bug", 2)
	}

	if t.callStack.HasActiveCall() {
		t.panicInvalidState("caller expected to not be in call state but we were, this is a bug", 2)
	}
}

// ensureInBlockOrTrx checks that we're in either a block or transaction
func (t *Tracer) ensureInBlockOrTrx() {
	if t.transaction == nil && t.block == nil {
		t.panicInvalidState("caller expected to be in either block or transaction state but we were not, this is a bug", 2)
	}
}

// ensureInBlockAndInTrxAndInCall checks that we're in a block, transaction, and call
func (t *Tracer) ensureInBlockAndInTrxAndInCall() {
	if t.transaction == nil || t.block == nil {
		t.panicInvalidState("caller expected to be in block and in transaction but we were not, this is a bug", 2)
	}

	if !t.callStack.HasActiveCall() {
		t.panicInvalidState("caller expected to be in call state but we were not, this is a bug", 2)
	}
}

// ensureInCall checks that we're in a call
func (t *Tracer) ensureInCall() {
	if !t.callStack.HasActiveCall() {
		t.panicInvalidState("caller expected to be in call state but we were not, this is a bug", 2)
	}
}

// ensureInSystemCall checks that we're in a system call
func (t *Tracer) ensureInSystemCall() {
	if !t.inSystemCall {
		t.panicInvalidState("caller expected to be in system call state but we were not, this is a bug", 2)
	}
}

// panicInvalidState panics with a detailed error message including:
// - The provided message
// - Caller location (file:line)
// - Current block number and hash (if in block)
// - Current transaction hash (if in transaction)
// - Current tracer state flags
func (t *Tracer) panicInvalidState(msg string, callerSkip int) {
	caller := "N/A"
	if _, file, line, ok := runtime.Caller(callerSkip); ok {
		caller = fmt.Sprintf("%s:%d", file, line)
	}

	if t.block != nil {
		msg += fmt.Sprintf(" at block #%d (%s)", t.block.Number, hex.EncodeToString(t.block.Hash))
	}

	if t.transaction != nil {
		msg += fmt.Sprintf(" in transaction %s", hex.EncodeToString(t.transaction.Hash))
	}

	panic(fmt.Errorf("%s (caller=%s, init=%t, inBlock=%t, inTransaction=%t, inCall=%t, isolated=%t)",
		msg, caller,
		t.chainConfig != nil,
		t.block != nil,
		t.transaction != nil,
		t.callStack.HasActiveCall(),
		t.transactionIsolated,
	))
}

// parseDelegation tries to parse a delegation designator from bytecode
// EIP-7702: Delegation format is 0xef0100 + 20-byte address (23 bytes total)
func parseDelegation(code []byte) ([20]byte, bool) {
	var delegationPrefix = []byte{0xef, 0x01, 0x00}

	if len(code) != 23 || !bytes.HasPrefix(code, delegationPrefix) {
		return [20]byte{}, false
	}

	var addr [20]byte
	copy(addr[:], code[len(delegationPrefix):])
	return addr, true
}

// ============================================================================
// Parallel Execution Helper Methods
// ============================================================================

// reorderTransactionOrdinals reorders all ordinals in a transaction trace.
//
// This is called during OnTxCommit to rebase the isolated tracer's local ordinals
// (which start from 0) to the coordinator's current ordinal.
//
// Returns the final ordinal after all elements have been reordered.
func (t *Tracer) reorderTransactionOrdinals(trx *pbeth.TransactionTrace, baseOrdinal uint64) uint64 {
	firehoseTrace("reordering transaction ordinals (base=%d, begin=%d)", baseOrdinal, trx.BeginOrdinal)

	// Reorder transaction-level ordinals
	trx.BeginOrdinal += baseOrdinal

	// Reorder all calls
	for _, call := range trx.Calls {
		t.reorderCallOrdinals(call, baseOrdinal)
	}

	// Reorder receipt logs
	if trx.Receipt != nil {
		for _, log := range trx.Receipt.Logs {
			log.Ordinal += baseOrdinal
		}
	}

	// Reorder end ordinal
	trx.EndOrdinal += baseOrdinal

	firehoseTrace("reordering complete (base=%d, end=%d)", baseOrdinal, trx.EndOrdinal)

	return trx.EndOrdinal
}

// normalizeSignaturePoint normalizes a signature point (R or S) to match native tracer behavior:
// - Returns nil if the value is all zeros (empty/unsigned transaction)
// - Otherwise returns the value as-is (already 32 bytes from [32]byte conversion)
//
// This matches the native tracer's normalizeSignaturePoint which returns nil for zero big.Int values
// whose Bytes() method returns an empty slice.
func normalizeSignaturePoint(value []byte) []byte {
	// Check if all bytes are zero
	for _, b := range value {
		if b != 0 {
			return value
		}
	}
	// All zeros - return nil to match native tracer behavior
	return nil
}

// CreateAddress computes the Ethereum address for a contract created using CREATE opcode.
// The address is derived as: keccak256(rlp([sender, nonce]))[12:]
//
// This matches go-ethereum's crypto.CreateAddress function behavior.
func CreateAddress(sender [20]byte, nonce uint64) [20]byte {
	// RLP encode [sender, nonce]
	// Using slice of interfaces for the RLP encoder
	data := []interface{}{
		sender[:],
		nonce,
	}

	rlpEncoded, err := rlp.Encode(data)
	if err != nil {
		// RLP encoding of address and nonce should never fail
		panic(fmt.Sprintf("failed to RLP encode CREATE address data: %v", err))
	}

	// Compute keccak256 hash
	hash := eth.Keccak256(rlpEncoded)

	// Extract last 20 bytes as the contract address
	var addr [20]byte
	copy(addr[:], hash[12:])
	return addr
}
