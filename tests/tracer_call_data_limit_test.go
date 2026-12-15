package tests

import (
	"bytes"
	"testing"

	firehose "github.com/streamingfast/evm-firehose-tracer-go/v5"
	pbeth "github.com/streamingfast/firehose-ethereum/types/pb/sf/ethereum/type/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mib = 1024 * 1024

func TestTracer_CallDataLimit_UnderTheLimitIsUntouched(t *testing.T) {
	tester := NewTracerTester(t).StartBlock()
	traceInternalCalls(tester, 10, 1024, 1024)
	tester.EndBlock(nil)

	tester.Validate(func(block *pbeth.Block) {
		for _, call := range block.TransactionTraces[0].Calls {
			assert.False(t, call.InputTruncated)
			assert.False(t, call.ReturnDataTruncated)
		}
		for _, call := range block.TransactionTraces[0].Calls[1:] {
			assert.Len(t, call.Input, 1024)
			assert.Len(t, call.ReturnData, 1024)
		}
	})
}

func TestTracer_CallDataLimit_InternalCallsPastTheTransactionLimitsAreTruncated(t *testing.T) {
	calls := firehose.MaxCallInputBytesPerTx/mib + 2

	tester := NewTracerTester(t).StartBlock()
	traceInternalCalls(tester, calls, mib, mib)
	// The next transaction starts with fresh limits.
	traceInternalCalls(tester, 1, mib, mib)
	tester.EndBlock(nil)

	tester.Validate(func(block *pbeth.Block) {
		trx := block.TransactionTraces[0]
		root := trx.Calls[0]
		assert.Len(t, root.Input, 256)
		assert.Len(t, root.ReturnData, 256)
		assert.False(t, root.InputTruncated || root.ReturnDataTruncated)

		internal := trx.Calls[1:]
		require.Len(t, internal, calls)

		// Call i has i MiB before it, so the first call cut is the one after the call that
		// reaches the limit, which is itself still recorded in full.
		fullInputs := firehose.MaxCallInputBytesPerTx/mib + 1
		fullReturnData := firehose.MaxReturnDataBytesPerTx/mib + 1
		for i, call := range internal {
			if i < fullInputs {
				assert.Len(t, call.Input, mib, "call %d", i)
				assert.False(t, call.InputTruncated, "call %d", i)
			} else {
				assert.Equal(t, bytes.Repeat([]byte{0xab}, 4), call.Input, "call %d", i)
				assert.True(t, call.InputTruncated, "call %d", i)
			}

			if i < fullReturnData {
				assert.Len(t, call.ReturnData, mib, "call %d", i)
				assert.False(t, call.ReturnDataTruncated, "call %d", i)
			} else {
				assert.Empty(t, call.ReturnData, "call %d", i)
				assert.True(t, call.ReturnDataTruncated, "call %d", i)
			}
		}

		next := block.TransactionTraces[1].Calls[1]
		assert.Len(t, next.Input, mib)
		assert.Len(t, next.ReturnData, mib)
		assert.False(t, next.InputTruncated || next.ReturnDataTruncated)
	})
}

func TestTracer_CallDataLimit_RootCallIsNeverTruncated(t *testing.T) {
	big := bytes.Repeat([]byte{0x01}, firehose.MaxCallInputBytesPerTx+1)

	tester := NewTracerTester(t).StartBlock().
		StartTrx(TestLegacyTrx).
		StartCall(AliceAddr, BobAddr, bigInt(0), 1_000_000, big).
		EndCall(big, 1_000_000).
		EndTrx(successReceipt(1_000_000), nil).
		EndBlock(nil)

	tester.Validate(func(block *pbeth.Block) {
		root := block.TransactionTraces[0].Calls[0]
		assert.Len(t, root.Input, len(big))
		assert.Len(t, root.ReturnData, len(big))
		assert.False(t, root.InputTruncated || root.ReturnDataTruncated)
	})
}

func TestTracer_CallDataLimit_SystemCallStartedWithinTransactionKeepsItsOwnCounters(t *testing.T) {
	calls := firehose.MaxCallInputBytesPerTx/mib + 2

	tester := NewTracerTester(t).StartBlock().
		StartTrx(TestLegacyTrx).
		StartCall(AliceAddr, BobAddr, bigInt(0), 1_000_000, []byte{0x01})

	// Internal calls of the transaction use up its input budget...
	for range calls {
		tester.StartCall(BobAddr, AliceAddr, bigInt(0), 1_000, bytes.Repeat([]byte{0xab}, mib)).EndCall(nil, 1_000)
	}

	// ... a system call starting within it has a fresh one, and the transaction gets its own back.
	tester.StartSystemCall().
		StartCall(SystemAddress, BeaconRootsAddress, bigInt(0), 1_000, []byte{0x01}).
		StartCall(BeaconRootsAddress, BobAddr, bigInt(0), 1_000, bytes.Repeat([]byte{0xcd}, 16)).
		EndCall(nil, 1_000).
		EndCall(nil, 1_000).
		EndSystemCall()

	tester.StartCall(BobAddr, AliceAddr, bigInt(0), 1_000, bytes.Repeat([]byte{0xab}, mib)).EndCall(nil, 1_000)
	tester.EndCall(nil, 1_000_000).EndTrx(successReceipt(1_000_000), nil).EndBlock(nil)

	tester.Validate(func(block *pbeth.Block) {
		require.Len(t, block.SystemCalls, 2)
		for _, call := range block.SystemCalls {
			assert.False(t, call.InputTruncated)
		}

		internal := block.TransactionTraces[0].Calls[1:]
		require.Len(t, internal, calls+1)
		assert.True(t, internal[len(internal)-1].InputTruncated, "the transaction kept its counters across the system call")
	})
}

// traceInternalCalls traces one transaction whose root call makes count sibling internal calls,
// each with inputLen bytes of input and returnLen bytes of return data.
func traceInternalCalls(tester *TracerTester, count, inputLen, returnLen int) {
	input := bytes.Repeat([]byte{0xab}, inputLen)
	output := bytes.Repeat([]byte{0xcd}, returnLen)

	tester.StartTrx(TestLegacyTrx).
		StartCall(AliceAddr, BobAddr, bigInt(0), 1_000_000, bytes.Repeat([]byte{0x01}, 256))
	for range count {
		tester.StartCall(BobAddr, AliceAddr, bigInt(0), 1_000, input).EndCall(output, 1_000)
	}
	tester.EndCall(bytes.Repeat([]byte{0x02}, 256), 1_000_000).EndTrx(successReceipt(1_000_000), nil)
}
