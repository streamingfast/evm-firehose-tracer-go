package firehose

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/emmansun/base64"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	pbeth "github.com/streamingfast/firehose-ethereum/types/pb/sf/ethereum/type/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
)

// blockOutput carries a block together with the precomputed context needed to
// format and write its "FIRE BLOCK" line. The context is captured before the
// tracer state is reset at the end of a block, so the (possibly concurrent)
// flushing path can render the line using the correct per-block state.
type blockOutput struct {
	block *pbeth.Block

	// libNum is the last irreversible block number to advertise for this block.
	libNum uint64

	// printedFlashBlockIndex is the value emitted in the flash-block-index slot of
	// the FIRE BLOCK line. It is 0 for non-flash blocks, equals the flash block
	// index for partials, and equals `Idx + 1000` for the final flash block
	// iteration (so partial indices 1..9 emit as 1..9 and the final 10th partial
	// emits as 1010), matching the Optimism Geth firehose tracer behavior.
	printedFlashBlockIndex uint64

	// partialIndex and lastPartial are the protocol 4.0 equivalent of printedFlashBlockIndex:
	// the flash block index (0 for non-flash blocks) and whether this is the final iteration.
	partialIndex uint64
	lastPartial  bool

	// startedAt is when the execution of the block started (OnBlockStart), zero when unknown.
	// Only used by protocol 4.0.
	startedAt time.Time

	// firstSeenAt is when the node first had the block, zero when unknown in which case
	// startedAt is used. Only used by protocol 4.0.
	firstSeenAt time.Time
}

// GetTestingOutputBuffer returns the output buffer from the tracer's config if it is a bytes.Buffer, otherwise returns nil
func (t *Tracer) GetTestingOutputBuffer() *bytes.Buffer {
	if buf, ok := t.config.OutputWriter.(*bytes.Buffer); ok {
		return buf
	}

	return nil
}

// printToFirehose writes a message to the Firehose output stream
func (t *Tracer) printToFirehose(args ...any) {
	t.flushToFirehose([]byte(fmt.Sprintln(args...)))
}

// maxWriteAttempts bounds how many times a short write to the output stream is retried.
const maxWriteAttempts = 10

// flushToFirehose writes bytes to the output stream, retrying short writes. It panics when
// the bytes still cannot be fully written, stopping the node instead of silently losing a block.
func (t *Tracer) flushToFirehose(data []byte) {
	var err error
	for attempt := 0; attempt < maxWriteAttempts; attempt++ {
		var written int
		written, err = t.outputWriter.Write(data)
		data = data[written:]
		if len(data) == 0 {
			return
		}
	}

	panic(fmt.Errorf("failed to write to Firehose output after %d attempts, %d bytes not written: %w", maxWriteAttempts, len(data), err))
}

// blockLineBuffers holds the scratch buffers used to render a FIRE BLOCK line. A traced
// block routinely marshals to several megabytes, so the buffers are kept and reused from
// one block to the next instead of being reallocated and garbage collected every time.
type blockLineBuffers struct {
	protocol string

	payload []byte
	line    []byte

	// maxEncodedLen is the encoded block size past which call data is truncated, zero means
	// [MaxBlockEncodedLen]. Only tests set it.
	maxEncodedLen int

	// Protocol 4.0 only: the serialized envelope prefix and suffix, built on the side.
	envelopePrefix []byte
	envelopeSuffix []byte
}

// writeBlock serializes and writes a block to the output stream, panicking on failure.
// It must not be called concurrently: blocks are written either synchronously from
// OnBlockEnd or by the single ConcurrentFlushQueue worker, never both.
func (t *Tracer) writeBlock(out *blockOutput) {
	line, err := t.blockLine.render(out)
	if err != nil {
		panic(fmt.Errorf("failed to print block #%d to Firehose output: %w", out.block.Number, err))
	}

	t.flushToFirehose(line)
}

// render serializes the block into a FIRE BLOCK line. The returned slice aliases the
// receiver's buffers and is only valid until the next call to render.
//
// Output format (one line):
//
//	FIRE BLOCK <block_num> <flash_block_idx> <block_hash> <prev_num> <prev_hash> <lib_num> <timestamp_unix_nano> <payload_base64>
//
// flash_block_idx is 0 for non-flash blocks; for flash blocks it is the current
// flash block index plus 1000 when this is the final iteration for the block.
func (b *blockLineBuffers) render(out *blockOutput) ([]byte, error) {
	if b.protocol == Protocol4_0 {
		return b.render4(out)
	}

	block := out.block

	// fitBlock already computed the encoded size, reuse it to size the buffer.
	size := fitBlock(block, cmp.Or(b.maxEncodedLen, MaxBlockEncodedLen))
	b.payload = slices.Grow(b.payload[:0], size)[:size]
	n, err := block.MarshalToSizedBufferVT(b.payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal block: %w", err)
	}
	payload := b.payload[len(b.payload)-n:]

	previousNum := uint64(0)
	if block.Number > 0 {
		previousNum = block.Number - 1
	}

	// Header fields are small; 2*32 bytes of hashes plus 5 numbers fit well under 256 bytes.
	line := slices.Grow(b.line[:0], 256+base64.StdEncoding.EncodedLen(len(payload))+1)
	line = append(line, "FIRE BLOCK "...)
	line = strconv.AppendUint(line, block.Number, 10)
	line = append(line, ' ')
	line = strconv.AppendUint(line, out.printedFlashBlockIndex, 10)
	line = append(line, ' ')
	line = hex.AppendEncode(line, block.Hash)
	line = append(line, ' ')
	line = strconv.AppendUint(line, previousNum, 10)
	line = append(line, ' ')
	line = hex.AppendEncode(line, block.Header.ParentHash)
	line = append(line, ' ')
	line = strconv.AppendUint(line, out.libNum, 10)
	line = append(line, ' ')
	line = strconv.AppendInt(line, block.MustTime().UnixNano(), 10)
	// **Important** The space separating the header from the payload is mandatory.
	line = append(line, ' ')
	line = base64.StdEncoding.AppendEncode(line, payload)
	line = append(line, '\n')

	b.line = line
	return line, nil
}

// computeLibNum computes the last irreversible block number to advertise for the
// given block using the current finality status. It mirrors the Optimism Geth
// firehose tracer logic:
//   - When finality is known, use LastFinalizedBlock.
//   - When finality is empty, fall back to max(blockNumber-200, 0).
//   - In all cases, never let libNum fall more than 200 blocks behind blockNumber.
//   - In all cases, never let libNum be greater than blockNumber.
func computeLibNum(blockNumber uint64, finality *FinalityStatus) uint64 {
	libNum := finality.LastFinalizedBlock()

	if finality.IsEmpty() {
		if blockNumber >= 200 {
			libNum = blockNumber - 200
		} else {
			libNum = 0
		}
	}

	// Cap: libNum must never trail blockNumber by more than 200 blocks.
	if blockNumber >= 200 && libNum < blockNumber-200 {
		libNum = blockNumber - 200
	}

	// Cap: libNum must never be ahead of blockNumber, which happens when a known block
	// is replayed (e.g. OnSkippedBlock during sync) while finality is already past it.
	if libNum > blockNumber {
		libNum = blockNumber
	}

	return libNum
}

// computePrintedFlashBlockIndex returns the value to emit in the flash-block-index
// slot of the FIRE BLOCK line. See blockOutput.printedFlashBlockIndex for details.
func computePrintedFlashBlockIndex(flashBlockIndex *uint64, isFinal bool) uint64 {
	if flashBlockIndex == nil {
		return 0
	}
	idx := *flashBlockIndex
	if isFinal {
		idx += 1000
	}
	return idx
}

// blockTypeURL is the type URL of the chain block carried in the payload of the envelope.
const blockTypeURL = "type.googleapis.com/sf.ethereum.type.v2.Block"

// protocolInitLine renders the "FIRE INIT 4.0" line, the declaration being all defaults (inline
// transport, BASE64 encoding, no compression) with the node info when both parts are known.
func protocolInitLine(nodeName, nodeVersion string) ([]byte, error) {
	init := &pbbstream.ProtocolInit{}
	if nodeName != "" && nodeVersion != "" {
		init.Info = &pbbstream.Info{Node: &pbbstream.NodeInfo{Name: nodeName, Version: nodeVersion}}
	}

	if err := init.Validate(); err != nil {
		return nil, err
	}

	encoded, err := protojson.Marshal(init)
	if err != nil {
		return nil, fmt.Errorf("marshal protocol init: %w", err)
	}

	// protojson output is deliberately unstable (random spaces), compact it to a single stable line.
	var compact bytes.Buffer
	if err := json.Compact(&compact, encoded); err != nil {
		return nil, fmt.Errorf("compact protocol init: %w", err)
	}

	line := append([]byte("FIRE INIT "+Protocol4_0+" "), compact.Bytes()...)
	return append(line, '\n'), nil
}

// render4 serializes the block into a protocol 4.0 FIRE BLOCK line:
//
//	FIRE BLOCK <envelope_len> <base64(envelope)>
//
// The envelope is a pbbstream.Block written in ascending field order. The chain block is
// marshaled once, straight into its final place in the buffer between the envelope prefix
// (fields 1-11 up to the payload bytes) and suffix (fields 12, 13 and the trailer 30), so the
// envelope costs no block-sized copy before the single base64 pass. The returned slice aliases
// the receiver's buffers and is only valid until the next call to render.
func (b *blockLineBuffers) render4(out *blockOutput) ([]byte, error) {
	emittedAt := time.Now()
	block := out.block

	// fitBlock truncates oversized call data and returns the encoded size.
	size := fitBlock(block, cmp.Or(b.maxEncodedLen, MaxBlockEncodedLen))

	parentNum := uint64(0)
	if block.Number > 0 {
		parentNum = block.Number - 1
	}

	// Any { type_url = 1, value = 2 }, with value being the chain block.
	anyLen := protowire.SizeTag(1) + protowire.SizeBytes(len(blockTypeURL)) + protowire.SizeTag(2) + protowire.SizeVarint(uint64(size)) + size

	prefix := b.envelopePrefix[:0]
	prefix = protowire.AppendTag(prefix, 1, protowire.VarintType)
	prefix = protowire.AppendVarint(prefix, block.Number)
	prefix = protowire.AppendTag(prefix, 2, protowire.BytesType)
	prefix = protowire.AppendVarint(prefix, uint64(hex.EncodedLen(len(block.Hash))))
	prefix = hex.AppendEncode(prefix, block.Hash)
	if parentHash := block.Header.GetParentHash(); len(parentHash) > 0 {
		prefix = protowire.AppendTag(prefix, 3, protowire.BytesType)
		prefix = protowire.AppendVarint(prefix, uint64(hex.EncodedLen(len(parentHash))))
		prefix = hex.AppendEncode(prefix, parentHash)
	}
	prefix = protowire.AppendTag(prefix, 4, protowire.BytesType)
	prefix = protowire.AppendVarint(prefix, uint64(sizeTimestamp(block.MustTime())))
	prefix = appendTimestamp(prefix, block.MustTime())
	prefix = appendUint64Field(prefix, 5, out.libNum)
	prefix = appendUint64Field(prefix, 10, parentNum)
	prefix = protowire.AppendTag(prefix, 11, protowire.BytesType)
	prefix = protowire.AppendVarint(prefix, uint64(anyLen))
	prefix = protowire.AppendTag(prefix, 1, protowire.BytesType)
	prefix = protowire.AppendString(prefix, blockTypeURL)
	prefix = protowire.AppendTag(prefix, 2, protowire.BytesType)
	prefix = protowire.AppendVarint(prefix, uint64(size))
	b.envelopePrefix = prefix

	suffix := b.envelopeSuffix[:0]
	suffix = appendUint64Field(suffix, 12, out.partialIndex)
	if out.lastPartial {
		suffix = protowire.AppendTag(suffix, 13, protowire.VarintType)
		suffix = protowire.AppendVarint(suffix, 1)
	}
	suffix = appendTrailer(suffix, out.startedAt, emittedAt, cmp.Or(out.firstSeenAt, out.startedAt))
	b.envelopeSuffix = suffix

	envelopeLen := len(prefix) + size + len(suffix)
	b.payload = slices.Grow(b.payload[:0], envelopeLen)[:envelopeLen]
	copy(b.payload, prefix)

	blockStart := len(prefix)
	if _, err := block.MarshalToSizedBufferVT(b.payload[blockStart : blockStart+size]); err != nil {
		return nil, fmt.Errorf("failed to marshal block: %w", err)
	}
	copy(b.payload[blockStart+size:], suffix)

	line := slices.Grow(b.line[:0], len("FIRE BLOCK ")+20+1+base64.StdEncoding.EncodedLen(envelopeLen)+1)
	line = append(line, "FIRE BLOCK "...)
	line = strconv.AppendUint(line, uint64(envelopeLen), 10)
	// **Important** The space separating the header from the payload is mandatory.
	line = append(line, ' ')
	line = base64.StdEncoding.AppendEncode(line, b.payload)
	line = append(line, '\n')

	b.line = line
	return line, nil
}

// appendUint64Field appends a varint field, skipped when the value is the default zero.
func appendUint64Field(b []byte, number protowire.Number, value uint64) []byte {
	if value == 0 {
		return b
	}

	b = protowire.AppendTag(b, number, protowire.VarintType)
	return protowire.AppendVarint(b, value)
}

// sizeTimestamp is the serialized size of a google.protobuf.Timestamp.
func sizeTimestamp(t time.Time) int {
	size := 0
	if seconds := t.Unix(); seconds != 0 {
		size += protowire.SizeTag(1) + protowire.SizeVarint(uint64(seconds))
	}
	if nanos := t.Nanosecond(); nanos != 0 {
		size += protowire.SizeTag(2) + protowire.SizeVarint(uint64(nanos))
	}
	return size
}

// appendTimestamp appends the content of a google.protobuf.Timestamp (no tag or length).
func appendTimestamp(b []byte, t time.Time) []byte {
	if seconds := t.Unix(); seconds != 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(seconds))
	}
	if nanos := t.Nanosecond(); nanos != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(nanos))
	}
	return b
}

// appendTrailer appends Block.trailer (field 30) holding the tracer timings in ascending field
// order (started_at 1, emitted_at 2, first_seen_at 4), nothing when none is known. A zero time
// is left out.
func appendTrailer(b []byte, startedAt, emittedAt, firstSeenAt time.Time) []byte {
	timings := [...]struct {
		number protowire.Number
		at     time.Time
	}{{1, startedAt}, {2, emittedAt}, {4, firstSeenAt}}

	timingsLen := 0
	for _, timing := range timings {
		if !timing.at.IsZero() {
			n := sizeTimestamp(timing.at)
			timingsLen += protowire.SizeTag(timing.number) + protowire.SizeVarint(uint64(n)) + n
		}
	}
	if timingsLen == 0 {
		return b
	}

	// BlockTrailer { timings = 1 }
	trailerLen := protowire.SizeTag(1) + protowire.SizeVarint(uint64(timingsLen)) + timingsLen

	b = protowire.AppendTag(b, 30, protowire.BytesType)
	b = protowire.AppendVarint(b, uint64(trailerLen))
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendVarint(b, uint64(timingsLen))
	for _, timing := range timings {
		if !timing.at.IsZero() {
			b = protowire.AppendTag(b, timing.number, protowire.BytesType)
			b = protowire.AppendVarint(b, uint64(sizeTimestamp(timing.at)))
			b = appendTimestamp(b, timing.at)
		}
	}
	return b
}

// partialIndexOf returns the flash block index, 0 for a block that is not a flash block.
func partialIndexOf(flashBlockIndex *uint64) uint64 {
	if flashBlockIndex == nil {
		return 0
	}
	return *flashBlockIndex
}
