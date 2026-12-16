package firehose

import (
	"bytes"
	"cmp"
	"slices"

	pbeth "github.com/streamingfast/firehose-ethereum/types/pb/sf/ethereum/type/v2"
)

// Limits on the call input and return data a block records.
//
// A transaction that passes large calldata to many internal calls can make a block far
// bigger than its gas usage suggests, and push it past the Firehose message size limit.
// Two limits keep blocks under it:
//
//   - Per transaction, while tracing. When the internal calls that started before a call have
//     passed more than [MaxCallInputBytesPerTx] of input in total, the call records only its
//     4-byte selector and sets Call.InputTruncated. Return data works the same way with
//     [MaxReturnDataBytesPerTx], counting the internal calls that ended before, and is left out
//     entirely (Call.ReturnDataTruncated). The call that passes a limit is still recorded in full.
//   - Per block, before encoding. When the block would encode to more than
//     [MaxBlockEncodedLen], [fitBlock] halves both per-transaction limits and applies them again
//     to every transaction and system call, until the block fits.
//
// Applying a lower limit to calls already traced with a higher one gives the same calls as
// tracing them with the lower limit in the first place, so a block's content depends only on the
// limit it ends up with.
//
// The root call of a transaction is never truncated: its input and return data are also in
// TransactionTrace.Input and TransactionTrace.ReturnData.
const (
	// MaxCallInputBytesPerTx is the input bytes the internal calls of one transaction may record
	// before later ones are cut to their selector.
	MaxCallInputBytesPerTx = 50 * 1024 * 1024

	// MaxReturnDataBytesPerTx is the return data bytes the internal calls of one transaction may
	// record before later ones are left out.
	MaxReturnDataBytesPerTx = 25 * 1024 * 1024

	// MaxBlockEncodedLen is the largest encoded block [fitBlock] lets through untouched. Its
	// base64 line stays well under the Firehose message size limit.
	MaxBlockEncodedLen = 1024 * 1024 * 1024

	// selectorLen is the length of the call input kept once the input limit is passed.
	selectorLen = 4
)

// selectorOf returns the part of a call input recorded once the limit is passed: its first
// 4 bytes (the selector).
func selectorOf(input []byte) []byte {
	return input[:min(len(input), selectorLen)]
}

// fitBlock truncates the calls of block until it encodes to at most maxLen bytes, and returns
// its encoded length.
//
// Each round halves the per-transaction input and return data limits, starting from
// [MaxCallInputBytesPerTx] and [MaxReturnDataBytesPerTx], and applies them to every transaction
// and system call. When both limits reach 0, only the first internal call of each transaction
// keeps its input and return data; if the block still does not fit, it is returned as is.
//
// The length is computed once and returned so the caller can reuse it to size its marshalling
// buffer instead of computing it again.
func fitBlock(block *pbeth.Block, maxLen int) int {
	size := block.SizeVT()
	if size <= maxLen {
		return size
	}

	return shrinkBlock(block, maxLen, size)
}

// shrinkBlock is the slow path of [fitBlock], only reached by a block over the limit.
func shrinkBlock(block *pbeth.Block, maxLen int, originalSize int) int {
	size := originalSize
	inputLimit := MaxCallInputBytesPerTx
	returnDataLimit := MaxReturnDataBytesPerTx
	var order []int

	for size > maxLen && (inputLimit > 0 || returnDataLimit > 0) {
		inputLimit /= 2
		returnDataLimit /= 2

		for _, trx := range block.TransactionTraces {
			order = truncateCalls(trx.Calls, inputLimit, returnDataLimit, order)
		}

		// System calls are appended in the order they end, so each one's root call closes it.
		for calls := range splitAfterRoot(block.SystemCalls) {
			order = truncateCalls(calls, inputLimit, returnDataLimit, order)
		}

		size = block.SizeVT()
		firehoseWarn("block #%d over %d bytes encoded, truncated its call inputs and return data with lower per-transaction limits (original_size=%d size=%d input_limit=%d return_data_limit=%d)",
			block.Number, maxLen, originalSize, size, inputLimit, returnDataLimit)
	}

	if size > maxLen {
		firehoseError("block #%d still over %d bytes encoded with the call input and return data limits at 0 (original_size=%d size=%d)",
			block.Number, maxLen, originalSize, size)
	}

	return size
}

// splitAfterRoot yields the system calls grouped by the root call (depth 0) that ends each group.
func splitAfterRoot(calls []*pbeth.Call) func(yield func([]*pbeth.Call) bool) {
	return func(yield func([]*pbeth.Call) bool) {
		start := 0
		for i, call := range calls {
			if call.Depth == 0 {
				if !yield(calls[start : i+1]) {
					return
				}
				start = i + 1
			}
		}

		if start < len(calls) {
			yield(calls[start:])
		}
	}
}

// truncateCalls applies the per-transaction limits to the calls of one transaction or system
// call.
//
// Inputs are counted in the order calls start and return data in the order they end, the order
// the tracer sees them while tracing. Calls already truncated count what they still hold. The
// order slice is scratch space, returned for reuse.
func truncateCalls(calls []*pbeth.Call, inputLimit, returnDataLimit int, order []int) []int {
	order = order[:0]
	for i := range calls {
		order = append(order, i)
	}

	slices.SortFunc(order, func(a, b int) int {
		return cmp.Compare(calls[a].BeginOrdinal, calls[b].BeginOrdinal)
	})

	total := 0
	for _, i := range order {
		call := calls[i]
		if call.Depth == 0 {
			continue
		}

		if total > inputLimit && len(call.Input) > selectorLen {
			// Clone so the large backing array can be freed.
			call.Input = bytes.Clone(call.Input[:selectorLen])
			call.InputTruncated = true
		}
		total += len(call.Input)
	}

	slices.SortFunc(order, func(a, b int) int {
		return cmp.Compare(calls[a].EndOrdinal, calls[b].EndOrdinal)
	})

	total = 0
	for _, i := range order {
		call := calls[i]
		if call.Depth == 0 {
			continue
		}

		if total > returnDataLimit && len(call.ReturnData) > 0 {
			call.ReturnData = nil
			call.ReturnDataTruncated = true
		}
		total += len(call.ReturnData)
	}

	return order
}
