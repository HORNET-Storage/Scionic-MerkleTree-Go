package scionic

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"math/bits"
	"os"
	"sync"
	"sync/atomic"
)

// Read-only random-access Store backed directly by a SCIONIC\x02 indexed
// bundle.
//
// Every bundle written by Export starts with its frames in parent-first order
// (so Import can stream and verify it without seeking) and ends with a sorted
// fixed-width lookup index plus a 28-byte trailer. BundleStore reads that
// trailer in O(1) seeks and serves any record, list, or chunk straight out of
// the bundle using a bounded O(1)-memory index block cache (at most O(log N)
// seeks worst case, typically 0–1 reads on honest trees) without unpacking or
// loading the full index into memory. Readers that implement [io.ReaderAt]
// (including [*os.File] and [*bytes.Reader]) use lock-free positioned reads so
// parallel verifiers and readers scale across cores without a shared reader
// lock.
//
// Like any [Store], low-level [BundleStore.Get] and [BundleStore.Lend] calls
// check frame bounds, kind, and length without re-hashing every returned
// payload; higher-level readers ([Verify], [Lookup], [ReadFile], [Responder])
// verify every hash against a trusted root or target. Callers invoking
// Store.Get or Store.Lend directly on an untrusted bundle must check the hash
// themselves.

const (
	maxBundleEntryBytes = 1 + MaxDigestBytes + 8 + 4
	// indexBlockBytes is the maximum byte size of one cached index block
	// (8 KiB -> 182 SHA-256 entries or 106 SHA3-512 entries per block).
	indexBlockBytes = 8 * 1024
	// indexCacheSlots is the fixed slot count of the direct-mapped lock-free
	// index block cache (256 * 8 KiB = at most ~2 MiB total, strictly O(1)
	// memory).
	indexCacheSlots = 256
	// maxScratchBufBytes caps the capacity of pooled reusable Lend buffers.
	maxScratchBufBytes = MaxChunkBytes + 16
)

func storedFrameTag(kind Stored) byte {
	switch kind {
	case StoredRecord:
		return byte(FrameRecord)
	case StoredFileList:
		return byte(FrameFileList)
	case StoredFolderList:
		return byte(FrameFolderList)
	case StoredChunk:
		return byte(FrameChunk)
	default:
		return 0
	}
}

func minFrameLen(alg HashAlg, kindTag byte) (int, bool) {
	switch FrameKind(kindTag) {
	case FrameRecord:
		return alg.RecordFixedBytes(), true
	case FrameFileList, FrameFolderList:
		return 1, true
	case FrameChunk:
		return 2, true
	default:
		return 0, false
	}
}

// maxFrameLen is the most bytes that a frame can have. No list of a tree is
// longer than its record says that all of its lists are together, so a longer
// one is refused before its bytes are read.
func maxFrameLen(alg HashAlg, kindTag byte, listBytes uint64) (uint64, bool) {
	switch FrameKind(kindTag) {
	case FrameRecord:
		return uint64(alg.MaxRecordBytes()), true
	case FrameChunk:
		return MaxChunkBytes + 1, true
	case FrameFileList, FrameFolderList:
		return max(listBytes, listBytes+1), true
	default:
		return 0, false
	}
}

func addChecked(a, b uint64) (uint64, bool) {
	sum, carry := bits.Add64(a, b, 0)
	return sum, carry == 0
}

func decodeIndexEntry(alg HashAlg, raw []byte) (tag byte, digest []byte, offset uint64, frameLen uint32) {
	dlen := alg.DigestLen()
	tag = raw[0]
	digest = raw[1 : 1+dlen]
	offset = binary.BigEndian.Uint64(raw[1+dlen : 1+dlen+8])
	frameLen = binary.BigEndian.Uint32(raw[1+dlen+8 : 1+dlen+12])
	return tag, digest, offset, frameLen
}

func validateFrameBounds(alg HashAlg, framesEnd, listBytes uint64, tag byte, frameOffset uint64, frameLen uint32) error {
	minLen, ok := minFrameLen(alg, tag)
	if !ok {
		return invalid("a bundle index entry has an unknown kind")
	}
	lenU64 := uint64(frameLen)
	if lenU64 < uint64(minLen) {
		return invalid("a bundle index entry has an invalid frame length")
	}
	if maxLen, bounded := maxFrameLen(alg, tag, listBytes); bounded && lenU64 > maxLen {
		return invalid("a bundle index entry exceeds the maximum frame length")
	}
	if frameOffset < uint64(len(BundleMagic)) {
		return invalid("a bundle index entry points into the bundle header")
	}
	frameEnd, ok := addChecked(frameOffset, 4)
	if ok {
		frameEnd, ok = addChecked(frameEnd, lenU64)
	}
	if !ok {
		return invalid("a bundle index entry overflows the frame section")
	}
	if frameEnd > framesEnd {
		return invalid("a bundle index entry points past the end of the frames")
	}
	return nil
}

func payloadLen(kind Stored, frameLen uint32) uint64 {
	if kind == StoredRecord {
		return uint64(frameLen)
	}
	return uint64(frameLen - 1)
}

func bundleSeekStart(r io.ReadSeeker, pos uint64, op string) error {
	if pos > math.MaxInt64 {
		return invalid("a bundle offset overflows seek")
	}
	if _, err := r.Seek(int64(pos), io.SeekStart); err != nil {
		return streamError(op, err)
	}
	return nil
}

func bundleReadExact(r io.Reader, buf []byte, op string) error {
	if _, err := io.ReadFull(r, buf); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return invalid("a bundle is cut short")
		}
		return streamError(op, err)
	}
	return nil
}

func headerSkip(kind Stored) int {
	if kind == StoredRecord {
		return 4
	}
	return 5
}

func checkFrameHeader(raw []byte, kind Stored, frameLen uint32) error {
	if binary.BigEndian.Uint32(raw[:4]) != frameLen {
		return invalid("a bundle frame length does not match its index entry")
	}
	if raw[4] != storedFrameTag(kind) {
		return invalid("a bundle frame tag does not match its index entry")
	}
	return nil
}

func compareEntryKey(eTag byte, eDigest []byte, targetTag byte, targetDigest []byte) int {
	if eTag < targetTag {
		return -1
	}
	if eTag > targetTag {
		return 1
	}
	return bytes.Compare(eDigest, targetDigest)
}

type cachedIndexBlock struct {
	blockIdx uint64
	data     []byte
}

type blockSearchKind uint8

const (
	blockSearchFound blockSearchKind = iota
	blockSearchMissing
	blockSearchBefore
	blockSearchAfter
)

type blockSearch struct {
	kind     blockSearchKind
	pos      uint64
	frameLen uint32
}

// BundleStore is a read-only [Store] backed directly by a SCIONIC\x02 indexed
// bundle.
//
// Opening a bundle performs O(1) seeks to validate the magic header, footer
// trailer, end-of-frames sentinel, and root record. Subsequent lookups search
// the sorted fixed-width index using a bounded O(1)-memory index block cache
// (at most O(log N) seeks worst case, typically 0–1 reads on honest trees), so
// large bundles can be inspected, verified, read by range, or served via
// [Responder] without unpacking them first.
//
// Readers that implement [io.ReaderAt] (such as [*os.File], [*bytes.Reader],
// and [*io.SectionReader]) perform lock-free positioned reads, allowing
// concurrent verifiers and readers to scale across CPU cores without a shared
// reader mutex. Other [io.ReadSeeker] implementations fall back to mutex-locked
// seek-and-read access.
//
// Like any [Store], [BundleStore.Get] and [BundleStore.Lend] check frame
// bounds, kind, and length without re-hashing every returned payload;
// higher-level readers ([Verify], [Lookup], [ReadFile], [Responder]) verify
// every hash against a trusted root or target.
//
// A BundleStore is safe for concurrent use by multiple goroutines.
type BundleStore struct {
	lock            sync.Mutex
	reader          io.ReadSeeker
	readerAt        io.ReaderAt
	closer          io.Closer
	closed          atomic.Bool
	indexCache      [indexCacheSlots]atomic.Pointer[cachedIndexBlock]
	splits          atomic.Pointer[[2]uint64]
	scratchPool     sync.Pool
	root            Root
	alg             HashAlg
	recordFrameLen  uint32
	listBytes       uint64
	framesEnd       uint64
	indexOffset     uint64
	entryCount      uint64
	entriesPerBlock uint64
}

// OpenBundleStore opens an indexed SCIONIC\x02 bundle file on disk as a
// read-only [Store]. Reads use positioned file I/O via [io.ReaderAt] with no
// shared reader mutex, allowing concurrent verifiers and readers to run in
// parallel across CPU cores. Call [BundleStore.Close] when done.
func OpenBundleStore(path string) (*BundleStore, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, ioError("open", path, err)
	}
	store, err := newBundleStore(file, file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return store, nil
}

// NewBundleStore opens an indexed SCIONIC\x02 bundle from any seekable reader.
// If r also implements [io.ReaderAt], reads use lock-free positioned I/O.
// Closing the returned BundleStore does not close r.
func NewBundleStore(r io.ReadSeeker) (*BundleStore, error) {
	if r == nil {
		return nil, invalid("a bundle reader is nil")
	}
	return newBundleStore(r, nil)
}

func newBundleStore(r io.ReadSeeker, closer io.Closer) (*BundleStore, error) {
	if err := bundleSeekStart(r, 0, "seek a bundle"); err != nil {
		return nil, err
	}
	var magic [len(BundleMagic)]byte
	if err := bundleReadExact(r, magic[:], "read a bundle header"); err != nil {
		return nil, err
	}
	if string(magic[:]) != BundleMagic {
		return nil, invalid("a stream does not start as a bundle does")
	}

	endPos, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, streamError("seek a bundle", err)
	}
	if endPos < 0 {
		return nil, invalid("a bundle has a negative length")
	}
	fileLen := uint64(endPos)
	minBundle := uint64(len(BundleMagic) + 12 + BundleTrailerBytes)
	if fileLen < minBundle {
		return nil, invalid("a bundle is too short to hold its index trailer")
	}

	if err := bundleSeekStart(r, fileLen-BundleTrailerBytes, "seek a bundle trailer"); err != nil {
		return nil, err
	}
	var trailer [BundleTrailerBytes]byte
	if err := bundleReadExact(r, trailer[:], "read a bundle trailer"); err != nil {
		return nil, err
	}
	if string(trailer[20:28]) != BundleIndexMagic {
		return nil, invalid("a bundle has no valid index trailer magic")
	}
	if trailer[1] != 0 || trailer[2] != 0 || trailer[3] != 0 {
		return nil, invalid("a bundle trailer has non-zero reserved bytes")
	}
	alg, ok := HashAlgFromCode(trailer[0])
	if !ok {
		return nil, invalid("a bundle trailer names an unknown hash algorithm")
	}
	entryCount := binary.BigEndian.Uint64(trailer[4:12])
	indexOffset := binary.BigEndian.Uint64(trailer[12:20])
	if entryCount == 0 {
		return nil, invalid("a bundle index has no entries")
	}

	entryWidth := uint64(bundleEntryBytes(alg))
	hi, indexBytes := bits.Mul64(entryCount, entryWidth)
	if hi != 0 {
		return nil, invalid("a bundle index overflows its length")
	}
	if indexOffset < 12 {
		return nil, invalid("a bundle index offset lies before its header")
	}
	framesEnd := indexOffset - 12
	expectedEnd, ok := addChecked(indexOffset, indexBytes)
	if ok {
		expectedEnd, ok = addChecked(expectedEnd, BundleTrailerBytes)
	}
	if !ok {
		return nil, invalid("a bundle index overflows the file")
	}
	if expectedEnd != fileLen {
		return nil, invalid("a bundle index geometry does not match its length")
	}
	minFramesEnd := uint64(len(BundleMagic) + 4 + alg.RecordFixedBytes())
	if framesEnd < minFramesEnd {
		return nil, invalid("a bundle frame section is too short for a record")
	}

	// Verify the end-of-frames sentinel (0u32) and entry_count header right
	// before the index entries.
	if err := bundleSeekStart(r, framesEnd, "seek a bundle sentinel"); err != nil {
		return nil, err
	}
	var sep [12]byte
	if err := bundleReadExact(r, sep[:], "read a bundle sentinel"); err != nil {
		return nil, err
	}
	if sep[0] != 0 || sep[1] != 0 || sep[2] != 0 || sep[3] != 0 {
		return nil, invalid("a bundle is missing its end-of-frames sentinel")
	}
	headerCount := binary.BigEndian.Uint64(sep[4:12])
	if headerCount != entryCount {
		return nil, invalid("a bundle index entry count disagrees with its trailer")
	}

	// Entry 0 must be the single root Record at offset 8.
	width := int(entryWidth)
	var raw [maxBundleEntryBytes]byte
	if err := bundleReadExact(r, raw[:width], "read a bundle index entry"); err != nil {
		return nil, err
	}
	kind0, digest0, offset0, len0 := decodeIndexEntry(alg, raw[:width])
	if kind0 != byte(FrameRecord) || offset0 != uint64(len(BundleMagic)) {
		return nil, invalid("a bundle index must start with the tree record at offset 8")
	}
	len0U64 := uint64(len0)
	end0, ok := addChecked(offset0, 4)
	if ok {
		end0, ok = addChecked(end0, len0U64)
	}
	if !ok || len0U64 < uint64(alg.RecordFixedBytes()) || len0U64 > uint64(alg.MaxRecordBytes()) || end0 > framesEnd {
		return nil, invalid("a bundle record index entry is out of bounds")
	}

	// If there is a second entry, it must not be another Record.
	if entryCount > 1 {
		var raw1 [maxBundleEntryBytes]byte
		if err := bundleReadExact(r, raw1[:width], "read a bundle index entry"); err != nil {
			return nil, err
		}
		if raw1[0] == byte(FrameRecord) {
			return nil, invalid("a bundle index holds more than one record")
		}
	}

	// Read and verify the root record frame at offset 8.
	if err := bundleSeekStart(r, offset0, "seek a bundle frame"); err != nil {
		return nil, err
	}
	recordFrame := make([]byte, 4+int(len0))
	if err := bundleReadExact(r, recordFrame, "read a bundle record"); err != nil {
		return nil, err
	}
	if err := checkFrameHeader(recordFrame, StoredRecord, len0); err != nil {
		return nil, err
	}
	recordBytes := recordFrame[4:]
	root := RootOfRecord(alg, recordBytes)
	rootHash := root.Hash()
	if !bytes.Equal(rootHash.rawBytes(), digest0) {
		return nil, hashMismatch("a record")
	}
	record, err := DecodeRecord(recordBytes)
	if err != nil {
		return nil, err
	}
	if record.Alg() != alg {
		return nil, invalid("a record uses another hash algorithm than its bundle")
	}

	ra, _ := r.(io.ReaderAt)
	entriesPerBlock := uint64(max(1, indexBlockBytes/width))
	return &BundleStore{
		reader:          r,
		readerAt:        ra,
		closer:          closer,
		root:            root,
		alg:             alg,
		recordFrameLen:  len0,
		listBytes:       record.Totals().ListBytes,
		framesEnd:       framesEnd,
		indexOffset:     indexOffset,
		entryCount:      entryCount,
		entriesPerBlock: entriesPerBlock,
	}, nil
}

// Close ends the use of the BundleStore: every later lookup fails with an
// error that matches [os.ErrClosed]. It also closes the underlying file if the
// BundleStore was opened with [OpenBundleStore]. It is safe to call more than
// once.
func (s *BundleStore) Close() error {
	s.lock.Lock()
	s.closed.Store(true)
	for i := range s.indexCache {
		s.indexCache[i].Store(nil)
	}
	s.splits.Store(nil)
	closer := s.closer
	s.closer = nil
	s.lock.Unlock()
	if closer != nil {
		return closer.Close()
	}
	return nil
}

// Root is the root of the tree held in this bundle.
func (s *BundleStore) Root() Root {
	return s.root
}

// Alg is the hash algorithm used by this bundle.
func (s *BundleStore) Alg() HashAlg {
	return s.alg
}

// EntryCount is how many unique indexed objects (record, lists, and chunks)
// this bundle holds.
func (s *BundleStore) EntryCount() uint64 {
	return s.entryCount
}

func (s *BundleStore) readExactAt(offset uint64, dest []byte, op string) error {
	if offset > math.MaxInt64 {
		return invalid("a bundle offset overflows seek")
	}
	end, ok := addChecked(offset, uint64(len(dest)))
	if !ok || end > math.MaxInt64 {
		return invalid("a bundle offset overflows seek")
	}
	if len(dest) == 0 {
		return nil
	}
	if s.readerAt != nil {
		pos := int64(offset)
		for len(dest) > 0 {
			n, err := s.readerAt.ReadAt(dest, pos)
			if n > 0 {
				pos += int64(n)
				dest = dest[n:]
			}
			if len(dest) == 0 {
				if err == nil || err == io.EOF {
					return nil
				}
				return streamError(op, err)
			}
			if err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					return invalid("a bundle is cut short")
				}
				return streamError(op, err)
			}
			if n == 0 {
				return invalid("a bundle is cut short")
			}
		}
		return nil
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if err := bundleSeekStart(s.reader, offset, op); err != nil {
		return err
	}
	return bundleReadExact(s.reader, dest, op)
}

func (s *BundleStore) loadBlock(blockIdx uint64) (uint64, uint64, []byte, error) {
	blkStart := blockIdx * s.entriesPerBlock
	if blkStart >= s.entryCount {
		return blkStart, blkStart, nil, nil
	}
	blkEnd := min(blkStart+s.entriesPerBlock, s.entryCount)
	slot := blockIdx & (indexCacheSlots - 1)
	if cached := s.indexCache[slot].Load(); cached != nil && cached.blockIdx == blockIdx {
		return blkStart, blkEnd, cached.data, nil
	}
	width := bundleEntryBytes(s.alg)
	byteLen := int(blkEnd-blkStart) * width
	bytePos := s.indexOffset + blkStart*uint64(width)
	buf := make([]byte, byteLen)
	if err := s.readExactAt(bytePos, buf, "read a bundle index block"); err != nil {
		return 0, 0, nil, err
	}
	s.indexCache[slot].Store(&cachedIndexBlock{
		blockIdx: blockIdx,
		data:     buf,
	})
	return blkStart, blkEnd, buf, nil
}

func (s *BundleStore) entryTagAt(idx uint64) (byte, error) {
	blockIdx := idx / s.entriesPerBlock
	blkStart, _, data, err := s.loadBlock(blockIdx)
	if err != nil {
		return 0, err
	}
	width := bundleEntryBytes(s.alg)
	offset := int(idx-blkStart) * width
	return data[offset], nil
}

func (s *BundleStore) lowerBoundTag(wantTag byte, lo, hi uint64) (uint64, error) {
	for lo < hi {
		mid := lo + (hi-lo)/2
		tag, err := s.entryTagAt(mid)
		if err != nil {
			return 0, err
		}
		if tag < wantTag {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, nil
}

func (s *BundleStore) tagBounds(targetTag byte) (uint64, uint64, error) {
	sp := s.splits.Load()
	if sp == nil {
		fs, err := s.lowerBoundTag(byte(FrameFolderList), 1, s.entryCount)
		if err != nil {
			return 0, 0, err
		}
		cs, err := s.lowerBoundTag(byte(FrameChunk), fs, s.entryCount)
		if err != nil {
			return 0, 0, err
		}
		computed := &[2]uint64{fs, cs}
		s.splits.Store(computed)
		sp = computed
	}
	folderStart, chunkStart := sp[0], sp[1]
	switch FrameKind(targetTag) {
	case FrameFileList:
		return 1, folderStart, nil
	case FrameFolderList:
		return folderStart, chunkStart, nil
	case FrameChunk:
		return chunkStart, s.entryCount, nil
	default:
		return 0, 0, nil
	}
}

func (s *BundleStore) searchBlock(blockIdx uint64, targetTag byte, targetDigest []byte) (blockSearch, error) {
	blkStart, blkEnd, data, err := s.loadBlock(blockIdx)
	if err != nil {
		return blockSearch{}, err
	}
	width := bundleEntryBytes(s.alg)
	count := int(blkEnd - blkStart)
	if count == 0 {
		return blockSearch{kind: blockSearchMissing}, nil
	}

	// Fast boundary check against first and last entries in this block.
	fTag, fDigest, fOff, fLen := decodeIndexEntry(s.alg, data[:width])
	cmpFirst := compareEntryKey(fTag, fDigest, targetTag, targetDigest)
	if cmpFirst > 0 {
		return blockSearch{kind: blockSearchBefore, pos: blkStart}, nil
	}
	if cmpFirst == 0 {
		if err := validateFrameBounds(s.alg, s.framesEnd, s.listBytes, fTag, fOff, fLen); err != nil {
			return blockSearch{}, err
		}
		return blockSearch{kind: blockSearchFound, pos: fOff, frameLen: fLen}, nil
	}
	if count == 1 {
		return blockSearch{kind: blockSearchAfter, pos: blkEnd}, nil
	}

	lastStart := (count - 1) * width
	lTag, lDigest, lOff, lLen := decodeIndexEntry(s.alg, data[lastStart:lastStart+width])
	cmpLast := compareEntryKey(lTag, lDigest, targetTag, targetDigest)
	if cmpLast < 0 {
		return blockSearch{kind: blockSearchAfter, pos: blkEnd}, nil
	}
	if cmpLast == 0 {
		if err := validateFrameBounds(s.alg, s.framesEnd, s.listBytes, lTag, lOff, lLen); err != nil {
			return blockSearch{}, err
		}
		return blockSearch{kind: blockSearchFound, pos: lOff, frameLen: lLen}, nil
	}

	// Target lies strictly within (first, last): binary search in memory.
	lo := 1
	hi := count - 1
	for lo < hi {
		mid := lo + (hi-lo)/2
		slice := data[mid*width : (mid+1)*width]
		eTag, eDigest, eOff, eLen := decodeIndexEntry(s.alg, slice)
		cmp := compareEntryKey(eTag, eDigest, targetTag, targetDigest)
		if cmp < 0 {
			lo = mid + 1
		} else if cmp > 0 {
			hi = mid
		} else {
			if err := validateFrameBounds(s.alg, s.framesEnd, s.listBytes, eTag, eOff, eLen); err != nil {
				return blockSearch{}, err
			}
			return blockSearch{kind: blockSearchFound, pos: eOff, frameLen: eLen}, nil
		}
	}
	return blockSearch{kind: blockSearchMissing}, nil
}

func (s *BundleStore) lookup(kind Stored, hash Hash) (uint64, uint32, bool, error) {
	if s.closed.Load() {
		return 0, 0, false, streamError("look in a bundle", os.ErrClosed)
	}
	if hash.Alg() != s.alg {
		return 0, 0, false, nil
	}
	if kind == StoredRecord {
		if hash == s.root.Hash() {
			return uint64(len(BundleMagic)), s.recordFrameLen, true, nil
		}
		return 0, 0, false, nil
	}
	targetTag := storedFrameTag(kind)
	if targetTag == 0 {
		return 0, 0, false, nil
	}
	targetDigest := hash.rawBytes()
	lo, hi, err := s.tagBounds(targetTag)
	if err != nil {
		return 0, 0, false, err
	}
	if lo >= hi {
		return 0, 0, false, nil
	}

	// Uniform-hash interpolation probe: cryptographic hashes are uniformly
	// distributed across [lo, hi), so one probe (+ at most one adjacent
	// block probe) hits the right 8 KiB block on honest bundles while
	// falling back to strict O(log N) binary search on skewed inputs.
	prefix := binary.BigEndian.Uint64(targetDigest[:8])
	span := hi - lo
	hi64, _ := bits.Mul64(prefix, span)
	guess := lo + hi64
	guessBlock := guess / s.entriesPerBlock
	res, err := s.searchBlock(guessBlock, targetTag, targetDigest)
	if err != nil {
		return 0, 0, false, err
	}
	switch res.kind {
	case blockSearchFound:
		return res.pos, res.frameLen, true, nil
	case blockSearchMissing:
		return 0, 0, false, nil
	case blockSearchBefore:
		hi = res.pos
		if lo < hi && guessBlock > 0 {
			adj, err := s.searchBlock(guessBlock-1, targetTag, targetDigest)
			if err != nil {
				return 0, 0, false, err
			}
			switch adj.kind {
			case blockSearchFound:
				return adj.pos, adj.frameLen, true, nil
			case blockSearchMissing:
				return 0, 0, false, nil
			case blockSearchBefore:
				hi = adj.pos
			case blockSearchAfter:
				lo = max(lo, adj.pos)
			}
		}
	case blockSearchAfter:
		lo = res.pos
		if lo < hi {
			adj, err := s.searchBlock(guessBlock+1, targetTag, targetDigest)
			if err != nil {
				return 0, 0, false, err
			}
			switch adj.kind {
			case blockSearchFound:
				return adj.pos, adj.frameLen, true, nil
			case blockSearchMissing:
				return 0, 0, false, nil
			case blockSearchBefore:
				hi = min(hi, adj.pos)
			case blockSearchAfter:
				lo = adj.pos
			}
		}
	}

	// Guaranteed O(log(N / entriesPerBlock)) binary search fallback.
	for lo < hi {
		mid := lo + (hi-lo)/2
		blockIdx := mid / s.entriesPerBlock
		res, err := s.searchBlock(blockIdx, targetTag, targetDigest)
		if err != nil {
			return 0, 0, false, err
		}
		switch res.kind {
		case blockSearchFound:
			return res.pos, res.frameLen, true, nil
		case blockSearchMissing:
			return 0, 0, false, nil
		case blockSearchBefore:
			hi = res.pos
		case blockSearchAfter:
			lo = res.pos
		}
	}
	return 0, 0, false, nil
}

func (s *BundleStore) takeScratch() *[]byte {
	if p, ok := s.scratchPool.Get().(*[]byte); ok {
		return p
	}
	return new([]byte)
}

func (s *BundleStore) returnScratch(p *[]byte) {
	if p == nil {
		return
	}
	if cap(*p) > maxScratchBufBytes {
		*p = nil
		return
	}
	*p = (*p)[:0]
	s.scratchPool.Put(p)
}

// Put refuses writes because a BundleStore is strictly read-only.
func (s *BundleStore) Put(Stored, Hash, []byte) error {
	return invalid("a bundle store is read-only")
}

// Remove refuses removals because a BundleStore is strictly read-only.
func (s *BundleStore) Remove(Stored, Hash) error {
	return invalid("a bundle store is read-only")
}

// Get reads the bytes stored under kind and hash from the bundle.
func (s *BundleStore) Get(kind Stored, hash Hash) ([]byte, bool, error) {
	offset, frameLen, found, err := s.lookup(kind, hash)
	if err != nil || !found {
		return nil, false, err
	}
	total := uint64(frameLen) + 4
	if total > uint64(maxInt) {
		return nil, false, limitExceeded("a bundle frame", uint64(maxInt), total)
	}
	raw := make([]byte, int(total))
	if err := s.readExactAt(offset, raw, "read a bundle frame"); err != nil {
		return nil, false, err
	}
	if err := checkFrameHeader(raw, kind, frameLen); err != nil {
		return nil, false, err
	}
	return raw[headerSkip(kind):], true, nil
}

// Size reports the byte length of the object stored under kind and hash
// without reading its payload.
func (s *BundleStore) Size(kind Stored, hash Hash) (uint64, bool, error) {
	_, frameLen, found, err := s.lookup(kind, hash)
	if err != nil || !found {
		return 0, false, err
	}
	return payloadLen(kind, frameLen), true, nil
}

// Has reports whether the bundle holds an object under kind and hash.
func (s *BundleStore) Has(kind Stored, hash Hash) (bool, error) {
	_, found, err := s.Size(kind, hash)
	return found, err
}

// Lend reads the object stored under kind and hash into a reusable buffer and
// lends it to with for the duration of the call.
func (s *BundleStore) Lend(kind Stored, hash Hash, with func(bytes []byte) error) (bool, error) {
	offset, frameLen, found, err := s.lookup(kind, hash)
	if err != nil || !found {
		return false, err
	}
	total := uint64(frameLen) + 4
	if total > uint64(maxInt) {
		return false, limitExceeded("a bundle frame", uint64(maxInt), total)
	}
	length := int(total)
	holder := s.takeScratch()
	buf := *holder
	if cap(buf) < length {
		buf = make([]byte, length)
	} else {
		buf = buf[:length]
	}
	*holder = buf
	defer s.returnScratch(holder)

	if err := s.readExactAt(offset, buf, "read a bundle frame"); err != nil {
		return false, err
	}
	if err := checkFrameHeader(buf, kind, frameLen); err != nil {
		return false, err
	}
	return true, with(buf[headerSkip(kind):length:length])
}

var (
	_ Store     = (*BundleStore)(nil)
	_ StoreHas  = (*BundleStore)(nil)
	_ StoreSize = (*BundleStore)(nil)
	_ StoreLend = (*BundleStore)(nil)
)
