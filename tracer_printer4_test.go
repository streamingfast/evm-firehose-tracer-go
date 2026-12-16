package firehose

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"math/big"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	pbeth "github.com/streamingfast/firehose-ethereum/types/pb/sf/ethereum/type/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// decodeBlockLine4 splits a protocol 4.0 FIRE BLOCK line and decodes its envelope, checking
// envelope_len against the decoded size.
func decodeBlockLine4(t *testing.T, line string) (envelope []byte, block *pbbstream.Block) {
	t.Helper()

	require.True(t, strings.HasSuffix(line, "\n"))
	parts := strings.Split(strings.TrimSuffix(line, "\n"), " ")
	require.Len(t, parts, 4)
	require.Equal(t, "FIRE", parts[0])
	require.Equal(t, "BLOCK", parts[1])

	envelopeLen, err := strconv.Atoi(parts[2])
	require.NoError(t, err)

	envelope, err = base64.StdEncoding.DecodeString(parts[3])
	require.NoError(t, err)
	require.Len(t, envelope, envelopeLen)

	block = &pbbstream.Block{}
	trailer, err := block.UnmarshalZeroCopy(envelope)
	require.NoError(t, err)
	require.NotZero(t, trailer.End, "trailer must be present")
	require.Equal(t, len(envelope), trailer.End, "trailer is last (canonical order)")
	require.NoError(t, block.Validate())

	return envelope, block
}

func TestRender4EnvelopeGolden(t *testing.T) {
	var buffer bytes.Buffer
	tracer := NewTracer(&Config{OutputWriter: &buffer, Protocol: Protocol4_0})

	for _, trxCount := range []int{0, 1, 7, 150} {
		block := newTracedTestBlock(trxCount)
		for _, trx := range block.TransactionTraces {
			for _, call := range trx.Calls {
				call.KeccakPreimages = nil // map, random marshal order
			}
		}

		startedAt := time.Now().Add(-50 * time.Millisecond)
		before := time.Now()
		buffer.Reset()
		tracer.writeBlock(&blockOutput{block: block, libNum: block.Number - 10, startedAt: startedAt})
		after := time.Now()

		envelope, got := decodeBlockLine4(t, buffer.String())

		chain, err := proto.Marshal(block)
		require.NoError(t, err)

		expected := &pbbstream.Block{
			Number:    block.Number,
			Id:        hex.EncodeToString(block.Hash),
			ParentId:  hex.EncodeToString(block.Header.ParentHash),
			Timestamp: timestamppb.New(block.MustTime()),
			LibNum:    block.Number - 10,
			ParentNum: block.Number - 1,
			Payload:   &anypb.Any{TypeUrl: "type.googleapis.com/sf.ethereum.type.v2.Block", Value: chain},
		}

		// Timings are checked on their own, they depend on the clock
		timings := got.Trailer.GetTimings()
		require.NotNil(t, timings)
		assert.Equal(t, startedAt.UnixNano(), timings.StartedAt.AsTime().UnixNano())
		emitted := timings.EmittedAt.AsTime()
		assert.False(t, emitted.Before(before.Truncate(time.Nanosecond)) || emitted.After(after), "emitted_at within render")
		assert.Equal(t, startedAt.UnixNano(), timings.FirstSeenAt.AsTime().UnixNano(), "first_seen_at falls back to started_at")
		assert.Zero(t, timings.ReceivedAt, "received_at never on the tracer wire")

		got.Trailer = nil
		require.True(t, proto.Equal(expected, got), "trx count %d:\nexpected %v\ngot      %v", trxCount, expected, got)

		// Canonical order: re-marshaling the decoded message reproduces the envelope bytes
		got.Trailer = &pbbstream.BlockTrailer{Timings: timings}
		remarshaled, err := proto.MarshalOptions{Deterministic: true}.Marshal(got)
		require.NoError(t, err)
		assert.Equal(t, envelope, remarshaled, "envelope is in canonical field order")
	}
}

func TestRender4FirstSeenAt(t *testing.T) {
	var buffer bytes.Buffer
	tracer := NewTracer(&Config{OutputWriter: &buffer, Protocol: Protocol4_0})
	block := newTracedTestBlock(1)

	startedAt := time.Unix(1700000010, 5)
	firstSeenAt := time.Unix(1700000009, 123456789)
	tracer.writeBlock(&blockOutput{block: block, startedAt: startedAt, firstSeenAt: firstSeenAt})

	envelope, got := decodeBlockLine4(t, buffer.String())
	timings := got.Trailer.Timings
	assert.Equal(t, firstSeenAt.UnixNano(), timings.FirstSeenAt.AsTime().UnixNano())
	assert.Equal(t, startedAt.UnixNano(), timings.StartedAt.AsTime().UnixNano())

	remarshaled, err := proto.MarshalOptions{Deterministic: true}.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, envelope, remarshaled, "canonical field order")
}

func TestRender4Partials(t *testing.T) {
	var buffer bytes.Buffer
	tracer := NewTracer(&Config{OutputWriter: &buffer, Protocol: Protocol4_0})
	block := newTracedTestBlock(2)

	tests := []struct {
		name         string
		partialIndex uint64
		lastPartial  bool
		printed      uint64
	}{
		{"not a flash block", 0, false, 0},
		{"partial 3", 3, false, 3},
		{"final partial 10", 10, true, 1010},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buffer.Reset()
			out := &blockOutput{block: block, libNum: 5, partialIndex: tt.partialIndex, lastPartial: tt.lastPartial}
			require.Equal(t, tt.printed, out.printedFlashBlockIndex())
			tracer.writeBlock(out)
			_, got := decodeBlockLine4(t, buffer.String())
			assert.Equal(t, int32(tt.partialIndex), got.PartialIndex)
			assert.Equal(t, tt.lastPartial, got.LastPartial)
		})
	}
}

func TestRender4NoStartedAtAndGenesis(t *testing.T) {
	var buffer bytes.Buffer
	tracer := NewTracer(&Config{OutputWriter: &buffer, Protocol: Protocol4_0})
	block := newTracedTestBlock(0)
	block.Number = 0
	block.Header.Number = 0
	block.Header.ParentHash = nil

	tracer.writeBlock(&blockOutput{block: block})
	_, got := decodeBlockLine4(t, buffer.String())
	assert.Zero(t, got.Number)
	assert.Zero(t, got.ParentNum)
	assert.Empty(t, got.ParentId)
	assert.Nil(t, got.Trailer.Timings.StartedAt)
	assert.Nil(t, got.Trailer.Timings.FirstSeenAt)
	assert.NotNil(t, got.Trailer.Timings.EmittedAt)
}

// A round trip through the reader (firehose-core consoleline.Splitter, protocol 4.0) was verified
// by hand with a go.work using both modules, firehose-core is not importable here without
// pulling the whole reader (and a newer Go) into this module. Feed the output of a tracer with
// Config.Protocol = Protocol4_0 to consoleline.NewSplitter and decode Block.Payload with
// (*pbbstream.Block).UnmarshalZeroCopy, which is what the tests below do on the bytes directly.

func TestProtocolInitLine(t *testing.T) {
	line, err := protocolInitLine("geth", "1.10.17-fh (deadbeef)")
	require.NoError(t, err)

	text := string(line)
	require.True(t, strings.HasSuffix(text, "\n"))
	assert.Equal(t, 1, strings.Count(text, "\n"))

	fields, ok := strings.CutPrefix(strings.TrimSuffix(text, "\n"), "FIRE INIT 4.0 ")
	require.True(t, ok, text)
	assert.JSONEq(t, `{"info":{"node":{"name":"geth","version":"1.10.17-fh (deadbeef)"}}}`, fields)

	// Same strictness as the reader: features strict, info lenient, defaults only
	init := &pbbstream.ProtocolInit{}
	require.NoError(t, protojson.UnmarshalOptions{}.Unmarshal([]byte(fields), init))
	require.NoError(t, init.Validate())
	assert.Nil(t, init.Features, "features omitted means inline, BASE64, NONE")
	assert.Equal(t, "geth", init.Info.Node.Name)

	line, err = protocolInitLine("", "")
	require.NoError(t, err)
	assert.Equal(t, "FIRE INIT 4.0 {}\n", string(line))
}

func TestTracerProtocol4Init(t *testing.T) {
	var buffer bytes.Buffer
	tracer := NewTracer(&Config{OutputWriter: &buffer, Protocol: Protocol4_0})
	tracer.OnBlockchainInit("geth", "1.0.0", &ChainConfig{ChainID: big.NewInt(1)}, nil)
	assert.Equal(t, "FIRE INIT 4.0 {\"info\":{\"node\":{\"name\":\"geth\",\"version\":\"1.0.0\"}}}\n", buffer.String())
}

func TestProtocol31Unchanged(t *testing.T) {
	var buffer bytes.Buffer
	for _, protocol := range []string{"", Protocol3_1} {
		tracer := NewTracer(&Config{OutputWriter: &buffer, Protocol: protocol})
		tracer.OnBlockchainInit("geth", "1.0.0", &ChainConfig{ChainID: big.NewInt(1)}, nil)
		assert.Equal(t, "FIRE INIT 3.1 firehose-evm-tracer/geth 1.0.0\n", buffer.String())
		buffer.Reset()

		out := &blockOutput{block: newTracedTestBlock(3), libNum: 7, partialIndex: 2, lastPartial: true, startedAt: time.Now()}
		for _, trx := range out.block.TransactionTraces {
			for _, call := range trx.Calls {
				call.KeccakPreimages = nil
			}
		}
		tracer.writeBlock(out)
		assert.Equal(t, referenceBlockLine(t, out), buffer.String())
		buffer.Reset()
	}
}

func TestUnsupportedProtocolPanics(t *testing.T) {
	assert.Panics(t, func() { NewTracer(&Config{Protocol: "5.0"}) })
}

// benchBlockLine measures one render of a block of trxCount transactions (or the real Base
// block when BENCH_BLOCK_PB points to a protobuf file).
func benchRender(b *testing.B, protocol string, out *blockOutput) {
	tracer := NewTracer(&Config{OutputWriter: discard{}, Protocol: protocol})
	line, err := tracer.blockLine.render(out)
	require.NoError(b, err)
	b.SetBytes(int64(len(line)))
	b.ReportAllocs()
	for b.Loop() {
		_, err = tracer.blockLine.render(out)
		require.NoError(b, err)
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func BenchmarkRender(b *testing.B) {
	for _, tc := range []struct {
		name string
		trx  int
	}{{"small", 10}, {"medium", 300}, {"large", 5000}} {
		out := &blockOutput{block: newTracedTestBlock(tc.trx), libNum: 1, startedAt: time.Now()}
		for _, protocol := range []string{Protocol3_1, Protocol4_0} {
			b.Run(tc.name+"/"+protocol, func(b *testing.B) { benchRender(b, protocol, out) })
		}
	}

	if path := os.Getenv("BENCH_BLOCK_PB"); path != "" {
		data, err := os.ReadFile(path)
		require.NoError(b, err)
		out := &blockOutput{block: unmarshalEthBlock(b, data), libNum: 1, startedAt: time.Now()}
		for _, protocol := range []string{Protocol3_1, Protocol4_0} {
			b.Run("real/"+protocol, func(b *testing.B) { benchRender(b, protocol, out) })
		}
	}
}

func unmarshalEthBlock(tb testing.TB, data []byte) *pbeth.Block {
	block := &pbeth.Block{}
	require.NoError(tb, proto.Unmarshal(data, block))
	return block
}

func TestRender4_FitsBlockBeforeEncoding(t *testing.T) {
	block := newLimitTestBlock(4, slices.Repeat([][2]int{{1024, 1024}}, 8))
	maxLen := block.SizeVT() / 2
	buffers := &blockLineBuffers{protocol: Protocol4_0, maxEncodedLen: maxLen}

	line, err := buffers.render(&blockOutput{block: block})
	require.NoError(t, err)

	_, envelope := decodeBlockLine4(t, string(line))
	chain := &pbeth.Block{}
	require.NoError(t, proto.Unmarshal(envelope.Payload.Value, chain))
	assert.LessOrEqual(t, len(envelope.Payload.Value), maxLen)
	assert.True(t, proto.Equal(block, chain), "the encoded block is the truncated one")
}
