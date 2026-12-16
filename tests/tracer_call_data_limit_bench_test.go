package tests

import (
	"bytes"
	"math/big"
	"testing"

	firehose "github.com/streamingfast/evm-firehose-tracer-go/v5"
)

// BenchmarkTracer_InternalCalls measures the call enter/exit hot path, where the call data
// limits cost one addition and one comparison per call.
func BenchmarkTracer_InternalCalls(b *testing.B) {
	chainConfig := &firehose.ChainConfig{ChainID: big.NewInt(1)}
	tracer := firehose.NewTracer(&firehose.Config{
		ChainConfig:  chainConfig,
		OutputWriter: &bytes.Buffer{},
	})
	tracer.OnBlockchainInit("test", "1.0.0", chainConfig, nil)

	input := bytes.Repeat([]byte{0xab}, 256)
	output := bytes.Repeat([]byte{0xcd}, 64)
	state := newMockStateDB()

	tracer.OnBlockStart(TestBlock)

	for b.Loop() {
		tracer.OnTxStart(TestLegacyTrx, state)
		tracer.OnCallEnter(0, byte(firehose.CallTypeCall), AliceAddr, BobAddr, input, 1_000_000, bigInt(0))
		for range 100 {
			tracer.OnCallEnter(1, byte(firehose.CallTypeCall), BobAddr, AliceAddr, input, 1_000, bigInt(0))
			tracer.OnCallExit(1, output, 1_000, nil, false)
		}
		tracer.OnCallExit(0, output, 1_000_000, nil, false)
		tracer.OnTxEnd(successReceipt(1_000_000), nil)
	}
}
