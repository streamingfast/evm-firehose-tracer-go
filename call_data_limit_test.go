package firehose

import (
	"bytes"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	pbeth "github.com/streamingfast/firehose-ethereum/types/pb/sf/ethereum/type/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type callShape struct {
	input, returnData                   int
	inputTruncated, returnDataTruncated bool
}

func TestTruncateCalls_AfterLimitIsPassed(t *testing.T) {
	calls := siblingCalls([][2]int{{6, 3}, {6, 3}, {2, 0}, {6, 3}})
	truncateCalls(calls, 10, 5, nil)

	assert.Equal(t, []callShape{
		// Root call: never truncated.
		{64, 64, false, false},
		// Nothing before it.
		{6, 3, false, false},
		// 6 input and 3 return data bytes before it: under both limits, recorded in full even
		// though it takes both totals over.
		{6, 3, false, false},
		// 12 > 10 and 6 > 5 before it, but nothing to leave out of a 2-byte input or an empty
		// return data.
		{2, 0, false, false},
		// 14 > 10: cut to the selector. 6 > 5: left out.
		{4, 0, true, true},
	}, shapes(calls))
}

func TestTruncateCalls_InputsCountInStartOrderAndReturnDataInEndOrder(t *testing.T) {
	// Call 1 starts first and ends last (it is the parent of call 2).
	calls := siblingCalls([][2]int{{8, 8}, {8, 8}})
	calls[1].EndOrdinal = 5
	calls[2].BeginOrdinal = 2
	calls[2].EndOrdinal = 3
	calls[2].Depth = 2

	truncateCalls(calls, 7, 7, nil)

	assert.Len(t, calls[1].Input, 8)
	assert.Len(t, calls[2].Input, 4)
	assert.Len(t, calls[2].ReturnData, 8)
	assert.Empty(t, calls[1].ReturnData)
}

func TestTruncateCalls_LowerLimitOnTruncatedCallsMatchesLowerLimitFromTheStart(t *testing.T) {
	sizes := [][2]int{{7, 5}, {9, 1}, {3, 8}, {12, 2}, {5, 5}, {1, 9}}

	for _, limits := range [][2]int{{20, 10}, {20, 3}, {30, 0}, {15, 14}} {
		high, low := limits[0], limits[1]

		twice := siblingCalls(sizes)
		truncateCalls(twice, high, high, nil)
		truncateCalls(twice, low, low, nil)

		once := siblingCalls(sizes)
		truncateCalls(once, low, low, nil)

		assert.Equal(t, shapes(once), shapes(twice), "high=%d low=%d", high, low)
	}
}

func TestFitBlock_LeavesBlockThatFitsUntouched(t *testing.T) {
	block := newLimitTestBlock(2, slices.Repeat([][2]int{{1024, 1024}}, 4))
	original := proto.Clone(block).(*pbeth.Block)

	size := fitBlock(block, original.SizeVT())

	assert.Equal(t, original.SizeVT(), size)
	assert.True(t, proto.Equal(original, block))
}

func TestFitBlock_HalvesLimitsUntilBlockFits(t *testing.T) {
	block := newLimitTestBlock(4, slices.Repeat([][2]int{{1024, 1024}}, 8))
	maxLen := block.SizeVT() / 2

	size := fitBlock(block, maxLen)

	require.LessOrEqual(t, size, maxLen)
	assert.Equal(t, block.SizeVT(), size)

	for _, trx := range block.TransactionTraces {
		root := trx.Calls[0]
		assert.False(t, root.InputTruncated || root.ReturnDataTruncated)
		assert.Len(t, root.Input, 64)

		// Truncation starts at some call and covers every call after it.
		first := slices.IndexFunc(trx.Calls, func(c *pbeth.Call) bool { return c.InputTruncated })
		require.GreaterOrEqual(t, first, 1)
		for _, call := range trx.Calls[first:] {
			assert.True(t, call.InputTruncated)
			assert.Len(t, call.Input, 4)
		}
		for _, call := range trx.Calls[1:first] {
			assert.Len(t, call.Input, 1024)
		}
	}

	systemRoot := block.SystemCalls[len(block.SystemCalls)-1]
	assert.Len(t, systemRoot.Input, 64)
}

func TestFitBlock_TruncatesEachSystemCallOnItsOwn(t *testing.T) {
	// Two system calls, each an internal call followed by the root call that ends it.
	block := &pbeth.Block{Number: 1}
	for range 2 {
		calls := siblingCalls([][2]int{{4096, 4096}, {4096, 4096}})
		// In end order: internal calls end before their root.
		calls = append(calls[1:], calls[0])
		block.SystemCalls = append(block.SystemCalls, calls...)
	}

	truncateAll := func(limit int) {
		order := []int(nil)
		for calls := range splitAfterRoot(block.SystemCalls) {
			order = truncateCalls(calls, limit, limit, order)
		}
	}
	truncateAll(4096)

	// Each group keeps its first internal call in full and cuts the second one, which would
	// not happen if the groups were counted together.
	var cut []bool
	for _, call := range block.SystemCalls {
		if call.Depth > 0 {
			cut = append(cut, call.InputTruncated)
		}
	}
	assert.Equal(t, []bool{false, false, false, false}, cut, "4096 is not passed yet by a group")

	truncateAll(0)
	cut = cut[:0]
	for _, call := range block.SystemCalls {
		if call.Depth > 0 {
			cut = append(cut, call.InputTruncated)
		}
	}
	assert.Equal(t, []bool{false, true, false, true}, cut)
}

func TestFitBlock_StopsWhenNothingIsLeftToTruncate(t *testing.T) {
	block := newLimitTestBlock(1, slices.Repeat([][2]int{{1024, 1024}}, 3))

	size := fitBlock(block, 1)

	assert.Equal(t, block.SizeVT(), size)
	calls := block.TransactionTraces[0].Calls
	// Nothing comes before the first internal call, so even a limit of 0 keeps it.
	assert.Len(t, calls[1].Input, 1024)
	assert.Len(t, calls[1].ReturnData, 1024)
	for _, call := range calls[2:] {
		assert.Len(t, call.Input, 4)
		assert.Empty(t, call.ReturnData)
	}
}

func TestRender_FitsBlockBeforeEncoding(t *testing.T) {
	block := newLimitTestBlock(4, slices.Repeat([][2]int{{1024, 1024}}, 8))
	maxLen := block.SizeVT() / 2
	buffers := &blockLineBuffers{maxEncodedLen: maxLen}

	line, err := buffers.render(&blockOutput{block: block, libNum: 0})
	require.NoError(t, err)

	parts := strings.Split(strings.TrimSuffix(string(line), "\n"), " ")
	payload, err := base64.StdEncoding.DecodeString(parts[len(parts)-1])
	require.NoError(t, err)
	assert.LessOrEqual(t, len(payload), maxLen)

	decoded := &pbeth.Block{}
	require.NoError(t, proto.Unmarshal(payload, decoded))
	assert.True(t, proto.Equal(block, decoded), "the encoded block is the truncated one")
	assert.True(t, block.TransactionTraces[0].Calls[len(block.TransactionTraces[0].Calls)-1].InputTruncated)
}

func TestRender_BlockUnderTheLimitIsUntouched(t *testing.T) {
	block := newLimitTestBlock(2, slices.Repeat([][2]int{{1024, 1024}}, 4))
	original := proto.Clone(block).(*pbeth.Block)

	_, err := (&blockLineBuffers{}).render(&blockOutput{block: block})
	require.NoError(t, err)

	assert.True(t, proto.Equal(original, block))
}

// siblingCalls returns a transaction's calls, root first, with the given internal call input and
// return data sizes. Calls are siblings under the root: each starts and ends before the next.
func siblingCalls(sizes [][2]int) []*pbeth.Call {
	calls := []*pbeth.Call{{
		Depth:        0,
		Input:        bytes.Repeat([]byte{0xaa}, 64),
		ReturnData:   bytes.Repeat([]byte{0xbb}, 64),
		BeginOrdinal: 0,
		EndOrdinal:   1000,
	}}

	for i, size := range sizes {
		calls = append(calls, &pbeth.Call{
			Depth:        1,
			Input:        bytes.Repeat([]byte{0x11}, size[0]),
			ReturnData:   bytes.Repeat([]byte{0x22}, size[1]),
			BeginOrdinal: uint64(1 + 2*i),
			EndOrdinal:   uint64(2 + 2*i),
		})
	}

	return calls
}

func shapes(calls []*pbeth.Call) []callShape {
	out := make([]callShape, len(calls))
	for i, call := range calls {
		out[i] = callShape{len(call.Input), len(call.ReturnData), call.InputTruncated, call.ReturnDataTruncated}
	}

	return out
}

func newLimitTestBlock(trxCount int, sizes [][2]int) *pbeth.Block {
	block := newTracedTestBlock(0)
	for range trxCount {
		block.TransactionTraces = append(block.TransactionTraces, &pbeth.TransactionTrace{Calls: siblingCalls(sizes)})
	}

	// In end order: the internal call ends before its root.
	calls := siblingCalls([][2]int{{4096, 4096}})
	block.SystemCalls = append(calls[1:], calls[0])

	return block
}
