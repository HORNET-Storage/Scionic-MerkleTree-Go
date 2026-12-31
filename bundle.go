package scionic

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"math/bits"
	"os"
	"sync"
)

// Read-only random-access Store backed directly by a SCIONIC\x02 indexed
// bundle.
//
// Every bundle written by Export starts with its frames in parent-first order
// (so Import can stream and verify it without seeking) and ends with a sorted
// fixed-width lookup index plus a 28-byte trailer. BundleStore reads that
// trailer in O(1) seeks and serves any record, list, or chunk straight out of
// the bundle in O(log N) seeks per lookup without unpacking or loading the
// index into memory.
//
// Like any [Store], low-level [BundleStore.Get] and [BundleStore.Lend] calls
// check frame bounds, kind, and length without re-hashing every returned
// payload; higher-level readers ([Verify], [Lookup], [ReadFile], [Responder])
// verify every hash against a trusted root or target. Callers invoking
// Store.Get or Store.Lend directly on an untrusted bundle must check the hash
// themselves.

const maxBundleEntryBytes = 1 + MaxDigestBytes + 8 + 4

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

func maxFrameLen(alg HashAlg, kindTag byte) (int, bool) {
	switch FrameKind(kindTag) {
	case FrameRecord:
		return alg.MaxRecordBytes(), true
	case FrameChunk:
		return MaxChunkBytes + 1, true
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

func validateFrameBounds(alg HashAlg, framesEnd uint64, tag byte, frameOffset uint64, frameLen uint32) error {
	minLen, ok := minFrameLen(alg, tag)
	if !ok {
		return invalid("a bundle index entry has an unknown kind")
	}
	lenU64 := uint64(frameLen)
	if lenU64 < uint64(minLen) {
		return invalid("a bundle index entry has an invalid frame length")
	}
	if maxLen, bounded := maxFrameLen(alg, tag); bounded && lenU64 > uint64(maxLen) {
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

func readFramePayload(r io.ReadSeeker, kind Stored, frameOffset uint64, frameLen uint32, dest []byte) error {
	if err := bundleSeekStart(r, frameOffset, "seek a bundle frame"); err != nil {
		return err
	}
	var head [5]byte
	if err := bundleReadExact(r, head[:], "read a bundle frame header"); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(head[:4]) != frameLen {
		return invalid("a bundle frame length does not match its index entry")
	}
	if head[4] != storedFrameTag(kind) {
		return invalid("a bundle frame tag does not match its index entry")
	}
	if kind == StoredRecord {
		if len(dest) > 0 {
			dest[0] = head[4]
			if err := bundleReadExact(r, dest[1:], "read a bundle record"); err != nil {
				return err
			}
		}
		return nil
	}
	return bundleReadExact(r, dest, "read a bundle frame")
}

// BundleStore is a read-only [Store] backed directly by a SCIONIC\x02 indexed
// bundle.
//
// Opening a bundle performs O(1) seeks to validate the magic header, footer
// trailer, end-of-frames sentinel, and root record. Subsequent lookups binary
// search the sorted fixed-width index in O(log N) seeks per lookup with O(1)
// memory, so large bundles can be inspected, verified, read by range, or
// served via [Responder] without unpacking them first.
//
// Like any [Store], [BundleStore.Get] and [BundleStore.Lend] check frame
// bounds, kind, and length without re-hashing every returned payload;
// higher-level readers ([Verify], [Lookup], [ReadFile], [Responder]) verify
// every hash against a trusted root or target.
//
// A BundleStore is safe for concurrent use by multiple goroutines.
type BundleStore struct {
	lock        sync.Mutex
	reader      io.ReadSeeker
	closer      io.Closer
	scratchLock sync.Mutex
	scratch     []byte
	root        Root
	alg         HashAlg
	framesEnd   uint64
	indexOffset uint64
	entryCount  uint64
}

// OpenBundleStore opens an indexed SCIONIC\x02 bundle file on disk as a
// read-only [Store]. Call [BundleStore.Close] when done.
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
	recordBytes := make([]byte, int(len0))
	if err := readFramePayload(r, StoredRecord, offset0, len0, recordBytes); err != nil {
		return nil, err
	}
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

	return &BundleStore{
		reader:      r,
		closer:      closer,
		root:        root,
		alg:         alg,
		framesEnd:   framesEnd,
		indexOffset: indexOffset,
		entryCount:  entryCount,
	}, nil
}

// Close closes the underlying file if the BundleStore was opened with
// [OpenBundleStore]. It is safe to call more than once.
func (s *BundleStore) Close() error {
	s.lock.Lock()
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

func (s *BundleStore) lookupLocked(kind Stored, hash Hash) (uint64, uint32, bool, error) {
	if hash.Alg() != s.alg {
		return 0, 0, false, nil
	}
	targetTag := storedFrameTag(kind)
	if targetTag == 0 {
		return 0, 0, false, nil
	}
	targetDigest := hash.rawBytes()
	width := bundleEntryBytes(s.alg)
	var raw [maxBundleEntryBytes]byte
	lo := uint64(0)
	hi := s.entryCount
	for lo < hi {
		mid := lo + (hi-lo)/2
		pos := s.indexOffset + mid*uint64(width)
		if err := bundleSeekStart(s.reader, pos, "seek a bundle index"); err != nil {
			return 0, 0, false, err
		}
		if err := bundleReadExact(s.reader, raw[:width], "read a bundle index entry"); err != nil {
			return 0, 0, false, err
		}
		entryTag, entryDigest, frameOffset, frameLen := decodeIndexEntry(s.alg, raw[:width])
		var cmp int
		if entryTag < targetTag {
			cmp = -1
		} else if entryTag > targetTag {
			cmp = 1
		} else {
			cmp = bytes.Compare(entryDigest, targetDigest)
		}
		if cmp < 0 {
			lo = mid + 1
		} else if cmp > 0 {
			hi = mid
		} else {
			if err := validateFrameBounds(s.alg, s.framesEnd, entryTag, frameOffset, frameLen); err != nil {
				return 0, 0, false, err
			}
			return frameOffset, frameLen, true, nil
		}
	}
	return 0, 0, false, nil
}

func (s *BundleStore) takeScratch() []byte {
	s.scratchLock.Lock()
	buf := s.scratch
	s.scratch = nil
	s.scratchLock.Unlock()
	return buf
}

func (s *BundleStore) returnScratch(buf []byte) {
	if cap(buf) > MaxChunkBytes {
		return
	}
	s.scratchLock.Lock()
	if cap(s.scratch) < cap(buf) {
		s.scratch = buf[:0]
	}
	s.scratchLock.Unlock()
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
	s.lock.Lock()
	defer s.lock.Unlock()
	offset, frameLen, found, err := s.lookupLocked(kind, hash)
	if err != nil || !found {
		return nil, false, err
	}
	pLen := payloadLen(kind, frameLen)
	if pLen > uint64(maxInt) {
		return nil, false, limitExceeded("a bundle frame", uint64(maxInt), pLen)
	}
	buf := make([]byte, int(pLen))
	if err := readFramePayload(s.reader, kind, offset, frameLen, buf); err != nil {
		return nil, false, err
	}
	return buf, true, nil
}

// Size reports the byte length of the object stored under kind and hash
// without reading its payload.
func (s *BundleStore) Size(kind Stored, hash Hash) (uint64, bool, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	_, frameLen, found, err := s.lookupLocked(kind, hash)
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
	buf := s.takeScratch()
	defer func() {
		s.returnScratch(buf)
	}()

	s.lock.Lock()
	offset, frameLen, found, err := s.lookupLocked(kind, hash)
	if err != nil || !found {
		s.lock.Unlock()
		return false, err
	}
	pLen := payloadLen(kind, frameLen)
	if pLen > uint64(maxInt) {
		s.lock.Unlock()
		return false, limitExceeded("a bundle frame", uint64(maxInt), pLen)
	}
	length := int(pLen)
	if cap(buf) < length {
		buf = make([]byte, length)
	} else {
		buf = buf[:length]
	}
	err = readFramePayload(s.reader, kind, offset, frameLen, buf)
	s.lock.Unlock()
	if err != nil {
		return false, err
	}
	return true, with(buf)
}

var (
	_ Store     = (*BundleStore)(nil)
	_ StoreHas  = (*BundleStore)(nil)
	_ StoreSize = (*BundleStore)(nil)
	_ StoreLend = (*BundleStore)(nil)
)
