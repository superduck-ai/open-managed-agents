package jsonl

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

type Compression string

const (
	CompressionZstd Compression = "zstd"
	CompressionNone Compression = "none"

	ZstdMagic            uint32 = 0xFD2FB528
	maxDecompressedFrame        = 64 << 20
)

type ZstdFrameRange struct {
	Start int
	End   int
}

type ZstdFrameScan struct {
	Frames    []ZstdFrameRange
	TornStart *int
}

var zstdEncoderPool = sync.Pool{
	New: func() any {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderCRC(true), zstd.WithEncoderConcurrency(1))
		if err != nil {
			return err
		}
		return enc
	},
}

var zstdDecoderPool = sync.Pool{
	New: func() any {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxDecompressedFrame))
		if err != nil {
			return err
		}
		return dec
	},
}

func ResolveCompression(c Compression) (Compression, error) {
	switch c {
	case "", CompressionZstd:
		return CompressionZstd, nil
	case CompressionNone:
		return CompressionNone, nil
	default:
		return "", fmt.Errorf("persistence: unsupported jsonl compression %q", c)
	}
}

func LogSuffix(c Compression) string {
	if c == CompressionNone {
		return ".jsonl"
	}
	return ".jsonl.zstd"
}

func oppositeCompression(c Compression) Compression {
	if c == CompressionNone {
		return CompressionZstd
	}
	return CompressionNone
}

func ScanZstdFrames(data []byte, maxFrames int) (ZstdFrameScan, error) {
	var frames []ZstdFrameRange
	offset := 0
	for offset < len(data) {
		end, torn, err := scanSingleZstdFrame(data, offset)
		if err != nil {
			return ZstdFrameScan{}, err
		}
		if torn {
			start := offset
			return ZstdFrameScan{Frames: frames, TornStart: &start}, nil
		}
		frames = append(frames, ZstdFrameRange{Start: offset, End: end})
		offset = end
		if maxFrames > 0 && len(frames) == maxFrames {
			return ZstdFrameScan{Frames: frames}, nil
		}
	}
	return ZstdFrameScan{Frames: frames}, nil
}

func scanSingleZstdFrame(data []byte, start int) (int, bool, error) {
	offset := start
	if len(data)-offset < 4 {
		return 0, true, nil
	}
	if binary.LittleEndian.Uint32(data[offset:offset+4]) != ZstdMagic {
		return 0, false, fmt.Errorf("corrupt Zstandard session log: invalid frame magic at byte %d", offset)
	}
	offset += 4
	if offset == len(data) {
		return 0, true, nil
	}
	descriptor := data[offset]
	offset++
	if (descriptor & 0x18) != 0 {
		return 0, false, fmt.Errorf("corrupt Zstandard session log: reserved frame-header bit at byte %d", offset-1)
	}
	remainingHeader, hasChecksum := zstdHeaderTailBytes(descriptor)
	if len(data)-offset < remainingHeader {
		return 0, true, nil
	}
	offset += remainingHeader
	offset, torn, err := scanZstdBlocks(data, offset)
	if err != nil || torn {
		return 0, torn, err
	}
	if hasChecksum {
		if len(data)-offset < 4 {
			return 0, true, nil
		}
		offset += 4
	}
	return offset, false, nil
}

func zstdHeaderTailBytes(descriptor byte) (int, bool) {
	contentSizeFlag := descriptor >> 6
	singleSegment := (descriptor & 0x20) != 0
	hasChecksum := (descriptor & 0x04) != 0
	dictFlag := descriptor & 0x03
	dictBytes := int(dictFlag)
	if dictFlag == 3 {
		dictBytes = 4
	}
	contentSizeBytes := 0
	if contentSizeFlag == 0 {
		if singleSegment {
			contentSizeBytes = 1
		}
	} else {
		contentSizeBytes = 1 << contentSizeFlag
	}
	windowBytes := 1
	if singleSegment {
		windowBytes = 0
	}
	return windowBytes + dictBytes + contentSizeBytes, hasChecksum
}

func scanZstdBlocks(data []byte, offset int) (int, bool, error) {
	for {
		if len(data)-offset < 3 {
			return 0, true, nil
		}
		blockHeader := uint32(data[offset]) | uint32(data[offset+1])<<8 | uint32(data[offset+2])<<16
		offset += 3
		lastBlock := (blockHeader & 1) != 0
		blockType := (blockHeader >> 1) & 0x03
		blockSize := int(blockHeader >> 3)
		if blockType == 0x03 {
			return 0, false, fmt.Errorf("corrupt Zstandard session log: reserved block type at byte %d", offset-3)
		}
		payloadBytes := blockSize
		if blockType == 0x01 {
			payloadBytes = 1
		}
		if len(data)-offset < payloadBytes {
			return 0, true, nil
		}
		offset += payloadBytes
		if lastBlock {
			return offset, false, nil
		}
	}
}

func CompressZstdFrame(input []byte) ([]byte, error) {
	pooled := zstdEncoderPool.Get()
	if err, ok := pooled.(error); ok {
		return nil, err
	}
	enc := pooled.(*zstd.Encoder)
	defer zstdEncoderPool.Put(enc)
	return enc.EncodeAll(input, nil), nil
}

func DecompressZstdFrame(frame []byte) ([]byte, error) {
	pooled := zstdDecoderPool.Get()
	if err, ok := pooled.(error); ok {
		return nil, err
	}
	dec := pooled.(*zstd.Decoder)
	defer zstdDecoderPool.Put(dec)
	return dec.DecodeAll(frame, nil)
}

func prepareTornZstdPrefix(torn []byte) []byte {
	if len(torn) < 5 || binary.LittleEndian.Uint32(torn[:4]) != ZstdMagic || (torn[4]&0x04) == 0 {
		return torn
	}
	buf := append([]byte(nil), torn...)
	buf[4] &^= 0x04
	remainingHeader, _ := zstdHeaderTailBytes(buf[4])
	if len(buf)-5 >= remainingHeader {
		if blocksEnd, tornBlock, err := scanZstdBlocks(buf, 5+remainingHeader); err == nil && !tornBlock {
			buf = buf[:blocksEnd]
		}
	}
	return buf
}

func DecompressZstdPrefix(torn []byte) ([]byte, error) {
	if len(torn) == 0 {
		return nil, nil
	}
	dec, err := zstd.NewReader(bytes.NewReader(prepareTornZstdPrefix(torn)), zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.IgnoreChecksum(true))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	var out bytes.Buffer
	chunk := make([]byte, 32<<10)
	for {
		n, readErr := dec.Read(chunk)
		if n > 0 {
			if out.Len()+n > maxDecompressedFrame {
				return out.Bytes(), errors.New("decompressed Zstandard prefix exceeds limit")
			}
			out.Write(chunk[:n])
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return out.Bytes(), nil
			}
			return out.Bytes(), readErr
		}
	}
}

func readFirstZstdFrameFromFile(file *os.File, threadUUID, path string) ([]byte, error) {
	var buf []byte
	chunk := make([]byte, 8<<10)
	for {
		n, readErr := file.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			scan, scanErr := ScanZstdFrames(buf, 1)
			if scanErr != nil {
				return nil, &persistence.CorruptionError{
					ThreadID: threadUUID,
					Path:     path,
					Reason:   scanErr.Error(),
					Cause:    scanErr,
				}
			}
			if len(scan.Frames) == 1 {
				return buf[scan.Frames[0].Start:scan.Frames[0].End], nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil, &persistence.CorruptionError{
					ThreadID: threadUUID,
					Path:     path,
					Reason:   "empty or header-less Zstandard session log",
				}
			}
			return nil, readErr
		}
		if len(buf) > maxDecompressedFrame {
			return nil, &persistence.CorruptionError{
				ThreadID: threadUUID,
				Path:     path,
				Reason:   "header frame exceeds limit",
			}
		}
	}
}

func readZstdHeaderLine(frame []byte, threadUUID, path string) (diskHeaderLine, error) {
	plain, err := DecompressZstdFrame(frame)
	if err != nil {
		return diskHeaderLine{}, &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "header frame failed validation",
			Cause:    err,
		}
	}
	if len(plain) == 0 || plain[len(plain)-1] != '\n' || bytes.IndexByte(plain[:len(plain)-1], '\n') >= 0 {
		return diskHeaderLine{}, &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "first frame is not exactly one header line",
		}
	}
	header, _, err := readHeaderLine(bufio.NewReader(bytes.NewReader(plain)), threadUUID, path)
	return header, err
}

func writeFullZstdDiskEntry(w io.Writer, codec persistence.MessageCodec, entry *persistence.ThreadEntry) (int64, error) {
	header := diskHeaderLine{
		Version:      SchemaVersion,
		SessionUUID:  entry.SessionUUID,
		ThreadUUID:   entry.ThreadUUID,
		HistoryEpoch: entry.HistoryEpoch,
		SummarySeq:   entry.SummarySeq,
		Summary:      entry.SummaryText,
	}
	hLine, err := marshalJSONLine(header)
	if err != nil {
		return 0, err
	}
	headerFrame, err := CompressZstdFrame(hLine)
	if err != nil {
		return 0, err
	}
	var total int64
	n, err := w.Write(headerFrame)
	total += int64(n)
	if err != nil {
		return total, err
	}
	if len(entry.Messages) == 0 {
		return total, nil
	}
	var batch bytes.Buffer
	for _, msg := range entry.Messages {
		rLine, encErr := encodeDiskRecord(codec, msg)
		if encErr != nil {
			return total, encErr
		}
		batch.Write(rLine)
	}
	batchFrame, err := CompressZstdFrame(batch.Bytes())
	if err != nil {
		return total, err
	}
	n, err = w.Write(batchFrame)
	total += int64(n)
	return total, err
}

func readZstdDiskEntry(data []byte, codec persistence.MessageCodec, sessionUUID, threadUUID, path string) (*persistence.ThreadEntry, int, []persistence.SequencedMessage, error) {
	scan, err := ScanZstdFrames(data, 0)
	if err != nil {
		return nil, 0, nil, &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   err.Error(),
			Cause:    err,
		}
	}
	if len(scan.Frames) == 0 {
		return nil, 0, nil, &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "empty or header-less Zstandard session log",
		}
	}
	headerFrame := scan.Frames[0]
	header, err := readZstdHeaderLine(data[headerFrame.Start:headerFrame.End], threadUUID, path)
	if err != nil {
		return nil, 0, nil, err
	}
	if header.SessionUUID != sessionUUID || header.ThreadUUID != threadUUID {
		return nil, 0, nil, &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "header session/thread identity mismatch",
		}
	}
	entry := newThreadEntryFromHeader(codec, sessionUUID, threadUUID, header)
	expectedSeq := header.SummarySeq + 1
	committedEnd := headerFrame.End
	for _, frame := range scan.Frames[1:] {
		plain, decErr := DecompressZstdFrame(data[frame.Start:frame.End])
		if decErr != nil {
			return nil, 0, nil, &persistence.CorruptionError{
				ThreadID: threadUUID,
				Path:     path,
				Reason:   fmt.Sprintf("frame at byte %d failed validation", frame.Start),
				Cause:    decErr,
			}
		}
		if len(plain) > 0 && plain[len(plain)-1] != '\n' {
			return nil, 0, nil, &persistence.CorruptionError{
				ThreadID: threadUUID,
				Path:     path,
				Reason:   fmt.Sprintf("complete frame at byte %d contains a torn JSONL record", frame.Start),
			}
		}
		msgs, ok := parseCompleteFrameRecords(codec, plain, expectedSeq)
		if !ok {
			return nil, 0, nil, &persistence.CorruptionError{
				ThreadID: threadUUID,
				Path:     path,
				Reason:   fmt.Sprintf("complete frame at byte %d contains invalid record", frame.Start),
			}
		}
		entry.Messages = append(entry.Messages, msgs...)
		if len(msgs) > 0 {
			entry.MaxSeq = msgs[len(msgs)-1].Seq
			expectedSeq = entry.MaxSeq + 1
		}
		committedEnd = frame.End
	}
	if scan.TornStart == nil {
		return entry, committedEnd, nil, nil
	}
	recovered := recoverTornZstdRecords(codec, data[*scan.TornStart:], expectedSeq)
	if len(recovered) > 0 {
		entry.Messages = append(entry.Messages, recovered...)
		entry.MaxSeq = recovered[len(recovered)-1].Seq
	}
	return entry, *scan.TornStart, recovered, nil
}

func parseCompleteFrameRecords(codec persistence.MessageCodec, plain []byte, expectedSeq int64) ([]persistence.SequencedMessage, bool) {
	reader := bufio.NewReader(bytes.NewReader(plain))
	var msgs []persistence.SequencedMessage
	for {
		line, complete, readErr := readBoundedLine(reader)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			return msgs, true
		}
		if !complete || (readErr != nil && !errors.Is(readErr, io.EOF)) {
			return nil, false
		}
		msg, ok := parseDiskRecord(codec, line, expectedSeq)
		if !ok {
			return nil, false
		}
		msgs = append(msgs, msg)
		expectedSeq++
		if errors.Is(readErr, io.EOF) {
			return msgs, true
		}
	}
}

func recoverTornZstdRecords(codec persistence.MessageCodec, torn []byte, expectedSeq int64) []persistence.SequencedMessage {
	plain, _ := DecompressZstdPrefix(torn)
	if len(plain) == 0 {
		return nil
	}
	reader := bufio.NewReader(bytes.NewReader(plain))
	var recovered []persistence.SequencedMessage
	for {
		line, complete, readErr := readBoundedLine(reader)
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if !complete || (readErr != nil && !errors.Is(readErr, io.EOF)) {
			break
		}
		msg, ok := parseDiskRecord(codec, line, expectedSeq)
		if !ok {
			break
		}
		recovered = append(recovered, msg)
		expectedSeq++
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return recovered
}
