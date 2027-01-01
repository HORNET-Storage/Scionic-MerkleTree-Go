package scionic

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func TestIndexedBundleStoreServesRandomAccessAndRejectsCorruption(t *testing.T) {
	tempDir := t.TempDir()
	payload := corpusBytes("bundle-store-payload", 3<<20)

	for _, cfg := range []struct {
		alg      HashAlg
		chunking Chunking
	}{
		{HashAlgSHA256, FastCDCV1},
		{HashAlgSHA256, FastCDC256kV1},
		{HashAlgSHA3_512, FastCDC256kV1},
	} {
		source := NewMemoryStore()
		builder := must[*Builder](t)(NewBuilderWithHash(source, cfg.chunking, cfg.alg))
		small := must[Target](t)(builder.FileFromBytes([]byte("hello scionic")))
		big := must[Target](t)(builder.FileFromBytes(payload))
		empty := must[Target](t)(builder.FileFromBytes(nil))
		top := must[Target](t)(builder.Folder([]Entry{
			plainEntry(t, "big.bin", big),
			plainEntry(t, "empty.bin", empty),
			plainEntry(t, "hello.txt", small),
		}))
		root := must[Root](t)(builder.Finish(top, ExtraData{}))

		path := filepath.Join(tempDir, cfg.alg.Name()+"-"+cfg.chunking.Tag()+".bundle")
		outFile := must[*os.File](t)(os.Create(path))
		if err := Export(source, root, outFile); err != nil {
			t.Fatal(err)
		}
		if err := outFile.Close(); err != nil {
			t.Fatal(err)
		}

		// Open directly from disk with zero unpacking.
		bundleStore := must[*BundleStore](t)(OpenBundleStore(path))
		defer bundleStore.Close()
		if bundleStore.Root() != root || bundleStore.Alg() != cfg.alg {
			t.Fatalf("%s/%s: root/alg mismatch: %v %v", cfg.alg, cfg.chunking, bundleStore.Root(), bundleStore.Alg())
		}
		summary := must[*Summary](t)(VerifyWith(bundleStore, root, VerifyOptions{Rechunk: true}))
		wantEntries := 1 + summary.Folders + summary.Files + summary.Record.Totals().Chunks
		if bundleStore.EntryCount() != wantEntries {
			t.Fatalf("%s/%s: entry count = %d, want %d", cfg.alg, cfg.chunking, bundleStore.EntryCount(), wantEntries)
		}

		// Lookup, whole-file read, and range read straight from BundleStore.
		found, ok, err := Lookup(bundleStore, root, "big.bin")
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if got := must[[]byte](t)(ReadFileBytes(bundleStore, found.Target())); !bytes.Equal(got, payload) {
			t.Fatalf("%s/%s: whole-file read mismatch", cfg.alg, cfg.chunking)
		}
		var sliceBuf bytes.Buffer
		if err := ReadRange(bundleStore, found.Target(), 700_000, 123_456, &sliceBuf); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(sliceBuf.Bytes(), payload[700_000:823_456]) {
			t.Fatalf("%s/%s: range read mismatch", cfg.alg, cfg.chunking)
		}
		foundEmpty, ok, err := Lookup(bundleStore, root, "empty.bin")
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if got := must[[]byte](t)(ReadFileBytes(bundleStore, foundEmpty.Target())); len(got) != 0 {
			t.Fatalf("%s/%s: empty file read non-empty", cfg.alg, cfg.chunking)
		}

		// Serve a Responder directly from BundleStore to both Remote and Fetch.
		peer := NewResponder(bundleStore)
		remote := must[*Remote](t)(OpenRemote(peer, root))
		var remoteSlice bytes.Buffer
		if err := remote.Read(found.Target(), 1_000_000, 4096, &remoteSlice); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(remoteSlice.Bytes(), payload[1_000_000:1_004_096]) {
			t.Fatalf("%s/%s: remote read mismatch", cfg.alg, cfg.chunking)
		}

		mirror := NewMemoryStore()
		fetched := must[*Summary](t)(Fetch(mirror, root, peer))
		if !sameSummary(fetched, summary) || !sameStores(mirror, source) {
			t.Fatalf("%s/%s: fetch from BundleStore mismatch", cfg.alg, cfg.chunking)
		}

		// Concurrent access across goroutines is race-free.
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var buf bytes.Buffer
				if err := ReadRange(bundleStore, found.Target(), 500_000, 32_768, &buf); err != nil {
					errCh <- err
					return
				}
				if !bytes.Equal(buf.Bytes(), payload[500_000:532_768]) {
					errCh <- invalid("concurrent read mismatch")
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		// BundleStore is strictly read-only and ignores mismatched-alg lookups.
		if err := bundleStore.Put(StoredChunk, HashOf(cfg.alg, []byte("x")), []byte("x")); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("Put = %v, want ErrInvalidData", err)
		}
		if err := bundleStore.Remove(StoredRecord, root.Hash()); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("Remove = %v, want ErrInvalidData", err)
		}
		otherAlg := HashAlgSHA3_512
		if cfg.alg == HashAlgSHA3_512 {
			otherAlg = HashAlgSHA256
		}
		if _, held, err := bundleStore.Get(StoredChunk, HashOf(otherAlg, []byte("x"))); err != nil || held {
			t.Fatalf("cross-alg Get = (%v, %v), want (false, nil)", held, err)
		}
		if held, err := bundleStore.Has(StoredChunk, HashOf(otherAlg, []byte("x"))); err != nil || held {
			t.Fatalf("cross-alg Has = (%v, %v), want (false, nil)", held, err)
		}

		// Close is idempotent.
		if err := bundleStore.Close(); err != nil {
			t.Fatal(err)
		}
		if err := bundleStore.Close(); err != nil {
			t.Fatal(err)
		}

		// Also test NewBundleStore on in-memory bytes.Reader and corruptions.
		raw := must[[]byte](t)(os.ReadFile(path))
		memStore := must[*BundleStore](t)(NewBundleStore(bytes.NewReader(raw)))
		if memStore.Root() != root {
			t.Fatal("in-memory BundleStore root mismatch")
		}
		if err := memStore.Close(); err != nil {
			t.Fatal(err)
		}

		// Nil reader rejected.
		if _, err := NewBundleStore(nil); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("NewBundleStore(nil) = %v, want ErrInvalidData", err)
		}

		trailerStart := len(raw) - BundleTrailerBytes
		indexOffset := int(binary.BigEndian.Uint64(raw[trailerStart+12 : trailerStart+20]))
		framesEnd := indexOffset - 12
		entryWidth := bundleEntryBytes(cfg.alg)

		// Trailing garbage byte refused by both Import and BundleStore.
		withTail := append(slices.Clone(raw), 0)
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(withTail)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("Import with trailing byte = %v", err)
		}
		if _, err := NewBundleStore(bytes.NewReader(withTail)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("BundleStore with trailing byte = %v", err)
		}

		// Corrupt trailer magic refused.
		badMagic := slices.Clone(raw)
		badMagic[len(badMagic)-1] ^= 1
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(badMagic)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("Import bad trailer magic = %v", err)
		}
		if _, err := NewBundleStore(bytes.NewReader(badMagic)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("BundleStore bad trailer magic = %v", err)
		}

		// Corrupt reserved byte in trailer refused.
		badReserved := slices.Clone(raw)
		badReserved[trailerStart+1] = 1
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(badReserved)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("Import bad reserved byte = %v", err)
		}
		if _, err := NewBundleStore(bytes.NewReader(badReserved)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("BundleStore bad reserved byte = %v", err)
		}

		// Corrupt sentinel (non-zero 4-byte end-of-frames marker) refused by BundleStore.
		badSentinel := slices.Clone(raw)
		badSentinel[framesEnd] = 1
		if _, err := NewBundleStore(bytes.NewReader(badSentinel)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("BundleStore bad sentinel = %v", err)
		}

		// Truncated right before sentinel refused by Import.
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(raw[:framesEnd])); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("Import EOF before sentinel = %v", err)
		}

		// Mismatched entry count between sentinel header and trailer refused.
		badCount := slices.Clone(raw)
		badCount[framesEnd+11] ^= 1
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(badCount)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("Import bad entry count = %v", err)
		}
		if _, err := NewBundleStore(bytes.NewReader(badCount)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("BundleStore bad entry count = %v", err)
		}

		// Unsorted index entries refused on streaming Import.
		if memStore.EntryCount() >= 3 {
			unsorted := slices.Clone(raw)
			e1 := indexOffset + entryWidth
			e2 := indexOffset + 2*entryWidth
			copy1 := slices.Clone(unsorted[e1:e2])
			copy2 := slices.Clone(unsorted[e2 : e2+entryWidth])
			copy(unsorted[e1:e2], copy2)
			copy(unsorted[e2:e2+entryWidth], copy1)
			if _, err := Import(NewMemoryStore(), root, bytes.NewReader(unsorted)); !errors.Is(err, ErrInvalidData) {
				t.Fatalf("Import unsorted index = %v", err)
			}

			// Duplicate second FrameRecord entry refused by both Import and BundleStore.
			dupRecord := slices.Clone(raw)
			dupRecord[e1] = byte(FrameRecord)
			if _, err := Import(NewMemoryStore(), root, bytes.NewReader(dupRecord)); !errors.Is(err, ErrInvalidData) {
				t.Fatalf("Import duplicate record entry = %v", err)
			}
			if _, err := NewBundleStore(bytes.NewReader(dupRecord)); !errors.Is(err, ErrInvalidData) {
				t.Fatalf("BundleStore duplicate record entry = %v", err)
			}
		}

		// Corrupted record bytes cause ErrHashMismatch on BundleStore open.
		badRecord := slices.Clone(raw)
		badRecord[len(BundleMagic)+6] ^= 0xff
		if _, err := NewBundleStore(bytes.NewReader(badRecord)); !errors.Is(err, ErrHashMismatch) {
			t.Fatalf("BundleStore corrupt record = %v, want ErrHashMismatch", err)
		}

		// Corrupted on-disk chunk frame header tag vs index entry fails on Get/Lend.
		bigList := must[*FileList](t)(FileOf(source, big))
		firstChunk := bigList.Items()[0]
		// Locate the first chunk frame by walking frames.
		corruptChunkTag := slices.Clone(raw)
		for pos := len(BundleMagic); pos < framesEnd; {
			fLen := int(binary.BigEndian.Uint32(corruptChunkTag[pos : pos+4]))
			if corruptChunkTag[pos+4] == byte(FrameChunk) && HashOf(cfg.alg, corruptChunkTag[pos+5:pos+4+fLen]) == firstChunk.Hash {
				corruptChunkTag[pos+4] = byte(FrameFileList)
				break
			}
			pos += 4 + fLen
		}
		bsCorrupt := must[*BundleStore](t)(NewBundleStore(bytes.NewReader(corruptChunkTag)))
		if _, _, err := bsCorrupt.Get(StoredChunk, firstChunk.Hash); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("BundleStore Get with wrong frame tag = %v, want ErrInvalidData", err)
		}
		if _, err := bsCorrupt.Lend(StoredChunk, firstChunk.Hash, func([]byte) error { return nil }); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("BundleStore Lend with wrong frame tag = %v, want ErrInvalidData", err)
		}
	}
}

func TestStreamingImportRejectsLyingBundleIndexOnEmptyAndPrePopulatedStores(t *testing.T) {
	for _, alg := range bothAlgs {
		source := NewMemoryStore()
		builder := must[*Builder](t)(NewBuilderWithHash(source, FastCDC256kV1, alg))
		a := must[Target](t)(builder.FileFromBytes([]byte("alpha")))
		b := must[Target](t)(builder.FileFromBytes([]byte("bravo")))
		top := must[Target](t)(builder.Folder([]Entry{
			plainEntry(t, "a.txt", a),
			plainEntry(t, "b.txt", b),
		}))
		root := must[Root](t)(builder.Finish(top, ExtraData{}))

		var buf bytes.Buffer
		if err := Export(source, root, &buf); err != nil {
			t.Fatal(err)
		}
		raw := buf.Bytes()

		// Valid bundle imports cleanly into both empty and pre-populated stores.
		dest := NewMemoryStore()
		if _, err := Import(dest, root, bytes.NewReader(raw)); err != nil {
			t.Fatalf("%s empty import: %v", alg, err)
		}
		if _, err := Import(dest, root, bytes.NewReader(raw)); err != nil {
			t.Fatalf("%s pre-populated import: %v", alg, err)
		}

		dlen := alg.DigestLen()
		entryWidth := bundleEntryBytes(alg)
		trailerStart := len(raw) - BundleTrailerBytes
		entryCount := int(binary.BigEndian.Uint64(raw[trailerStart+4 : trailerStart+12]))
		indexOffset := int(binary.BigEndian.Uint64(raw[trailerStart+12 : trailerStart+20]))
		if entryCount < 5 {
			t.Fatalf("%s expected at least 5 index entries, got %d", alg, entryCount)
		}

		// 1. Entry 0 claims one extra byte of record length (within framesEnd).
		badRecLen := slices.Clone(raw)
		lenPos := indexOffset + 1 + dlen + 8
		origLen := binary.BigEndian.Uint32(badRecLen[lenPos : lenPos+4])
		binary.BigEndian.PutUint32(badRecLen[lenPos:lenPos+4], origLen+1)
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(badRecLen)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s bad record length (empty store) = %v, want ErrInvalidData", alg, err)
		}
		if _, err := Import(dest, root, bytes.NewReader(badRecLen)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s bad record length (pre-populated store) = %v, want ErrInvalidData", alg, err)
		}

		// 2. Last two chunk rows swap offsets (stays strictly sorted by key).
		swapped := slices.Clone(raw)
		r1 := indexOffset + (entryCount-2)*entryWidth + 1 + dlen
		r2 := indexOffset + (entryCount-1)*entryWidth + 1 + dlen
		meta1 := slices.Clone(swapped[r1 : r1+12])
		meta2 := slices.Clone(swapped[r2 : r2+12])
		copy(swapped[r1:r1+12], meta2)
		copy(swapped[r2:r2+12], meta1)
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(swapped)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s swapped offsets (empty store) = %v, want ErrInvalidData", alg, err)
		}
		if _, err := Import(dest, root, bytes.NewReader(swapped)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s swapped offsets (pre-populated store) = %v, want ErrInvalidData", alg, err)
		}

		// 3. Last index row lies about its digest (replacing with 0xff..ff, still sorted).
		badDigest := slices.Clone(raw)
		dPos := indexOffset + (entryCount-1)*entryWidth + 1
		for i := dPos; i < dPos+dlen; i++ {
			badDigest[i] = 0xff
		}
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(badDigest)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s forged digest (empty store) = %v, want ErrInvalidData", alg, err)
		}
		if _, err := Import(dest, root, bytes.NewReader(badDigest)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s forged digest (pre-populated store) = %v, want ErrInvalidData", alg, err)
		}

		// 4. Last index row shifts offset by -1 (still within framesEnd).
		badOffset := slices.Clone(raw)
		oPos := indexOffset + (entryCount-1)*entryWidth + 1 + dlen
		origOff := binary.BigEndian.Uint64(badOffset[oPos : oPos+8])
		binary.BigEndian.PutUint64(badOffset[oPos:oPos+8], origOff-1)
		if _, err := Import(NewMemoryStore(), root, bytes.NewReader(badOffset)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s shifted offset-1 (empty store) = %v, want ErrInvalidData", alg, err)
		}
		if _, err := Import(dest, root, bytes.NewReader(badOffset)); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s shifted offset-1 (pre-populated store) = %v, want ErrInvalidData", alg, err)
		}
	}
}

// readSeekerOnly wraps an io.ReadSeeker without implementing io.ReaderAt so
// tests can exercise BundleStore's mutex-locked seek-and-read fallback path.
type readSeekerOnly struct {
	r io.ReadSeeker
}

func (rs *readSeekerOnly) Read(p []byte) (int, error) {
	return rs.r.Read(p)
}

func (rs *readSeekerOnly) Seek(offset int64, whence int) (int64, error) {
	return rs.r.Seek(offset, whence)
}

// exactEOFReaderAt returns (len(p), io.EOF) whenever a positioned read ends at
// exact EOF, and splits multi-byte reads to exercise io.ReaderAt looping.
type exactEOFReaderAt struct {
	*bytes.Reader
	data []byte
}

func (r *exactEOFReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(r.data)) {
		return 0, io.EOF
	}
	avail := r.data[off:]
	if len(avail) == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(avail) < len(p) {
		n := copy(p, avail)
		return n, io.EOF
	}
	if len(avail) == len(p) {
		// Contract: returning n == len(p) with err == io.EOF is a complete read.
		n := copy(p, avail)
		return n, io.EOF
	}
	// Return a partial chunk with nil error to test the ReadAt loop as well.
	step := min(len(p), 37)
	n := copy(p[:step], avail)
	return n, nil
}

func TestBundleStoreHandlesManyTinyFilesAcrossBlocksAndParallelVerify(t *testing.T) {
	tempDir := t.TempDir()

	for _, cfg := range []struct {
		alg       HashAlg
		fileCount int
	}{
		{HashAlgSHA256, 1200},
		{HashAlgSHA3_512, 400},
	} {
		source := NewMemoryStore()
		builder := must[*Builder](t)(NewBuilderWithHash(source, FastCDCV1, cfg.alg))
		entries := make([]Entry, 0, cfg.fileCount)
		for i := range cfg.fileCount {
			content := fmt.Sprintf("tiny-file-%s-%05d-payload", cfg.alg.Name(), i)
			target := must[Target](t)(builder.FileFromBytes([]byte(content)))
			entries = append(entries, plainEntry(t, fmt.Sprintf("f%05d.txt", i), target))
		}
		top := must[Target](t)(builder.Folder(entries))
		root := must[Root](t)(builder.Finish(top, ExtraData{}))

		path := filepath.Join(tempDir, fmt.Sprintf("many-%s.bundle", cfg.alg.Name()))
		outFile := must[*os.File](t)(os.Create(path))
		bw := bufio.NewWriter(outFile)
		if err := Export(source, root, bw); err != nil {
			_ = outFile.Close()
			t.Fatal(err)
		}
		if err := bw.Flush(); err != nil {
			_ = outFile.Close()
			t.Fatal(err)
		}
		if err := outFile.Close(); err != nil {
			t.Fatal(err)
		}

		raw := must[[]byte](t)(os.ReadFile(path))

		fileStore := must[*BundleStore](t)(OpenBundleStore(path))
		defer fileStore.Close()
		if fileStore.readerAt == nil {
			t.Fatalf("%s: expected OpenBundleStore to use io.ReaderAt", cfg.alg)
		}

		memStore := must[*BundleStore](t)(NewBundleStore(bytes.NewReader(raw)))
		if memStore.readerAt == nil {
			t.Fatalf("%s: expected bytes.Reader BundleStore to use io.ReaderAt", cfg.alg)
		}

		seekOnly := &readSeekerOnly{r: bytes.NewReader(raw)}
		if _, ok := any(seekOnly).(io.ReaderAt); ok {
			t.Fatal("readSeekerOnly unexpectedly implements io.ReaderAt")
		}
		seekStore := must[*BundleStore](t)(NewBundleStore(seekOnly))
		if seekStore.readerAt != nil {
			t.Fatalf("%s: expected readSeekerOnly BundleStore to use mutex fallback", cfg.alg)
		}

		var baseline *Summary
		for _, tc := range []struct {
			name  string
			store *BundleStore
		}{
			{"file-ReaderAt", fileStore},
			{"mem-ReaderAt", memStore},
			{"seek-MutexFallback", seekStore},
		} {
			wantMinEntries := uint64(1 + 1 + cfg.fileCount*2)
			if tc.store.EntryCount() < wantMinEntries {
				t.Fatalf("%s/%s: entry count = %d, want >= %d", cfg.alg, tc.name, tc.store.EntryCount(), wantMinEntries)
			}

			summary := must[*Summary](t)(VerifyWith(tc.store, root, VerifyOptions{Workers: 0}))
			if summary.Files != uint64(cfg.fileCount) {
				t.Fatalf("%s/%s: verified files = %d, want %d", cfg.alg, tc.name, summary.Files, cfg.fileCount)
			}
			if baseline == nil {
				baseline = summary
			} else if !sameSummary(summary, baseline) {
				t.Fatalf("%s/%s: summary mismatch vs file-ReaderAt", cfg.alg, tc.name)
			}

			// Spot-check random lookups, whole-file reads, Lend, Size, Has, and missing keys.
			for _, idx := range []int{0, 1, cfg.fileCount / 3, cfg.fileCount / 2, cfg.fileCount - 1} {
				name := fmt.Sprintf("f%05d.txt", idx)
				found, ok, err := Lookup(tc.store, root, name)
				if err != nil || !ok {
					t.Fatalf("%s/%s: Lookup(%s) = (%v, %v)", cfg.alg, tc.name, name, ok, err)
				}
				want := []byte(fmt.Sprintf("tiny-file-%s-%05d-payload", cfg.alg.Name(), idx))
				got := must[[]byte](t)(ReadFileBytes(tc.store, found.Target()))
				if !bytes.Equal(got, want) {
					t.Fatalf("%s/%s: content mismatch for %s", cfg.alg, tc.name, name)
				}
				size, held, err := tc.store.Size(StoredFileList, found.Hash())
				if err != nil || !held || size == 0 {
					t.Fatalf("%s/%s: Size(file %s) = (%d, %v, %v)", cfg.alg, tc.name, name, size, held, err)
				}
			}

			missing := HashOf(cfg.alg, []byte("definitely-not-in-bundle"))
			for _, kind := range []Stored{StoredChunk, StoredFileList, StoredFolderList, StoredRecord} {
				if held, err := tc.store.Has(kind, missing); err != nil || held {
					t.Fatalf("%s/%s: Has(%v, missing) = (%v, %v), want (false, nil)", cfg.alg, tc.name, kind, held, err)
				}
				if got, held, err := tc.store.Get(kind, missing); err != nil || held || got != nil {
					t.Fatalf("%s/%s: Get(%v, missing) = (%v, %v, %v), want (nil, false, nil)", cfg.alg, tc.name, kind, got, held, err)
				}
			}
			if held, err := tc.store.Has(StoredRecord, root.Hash()); err != nil || !held {
				t.Fatalf("%s/%s: Has(StoredRecord, root) = (%v, %v), want (true, nil)", cfg.alg, tc.name, held, err)
			}
		}

		// Verify concurrent Close() is idempotent and race-free.
		if err := fileStore.Close(); err != nil {
			t.Fatal(err)
		}
		if err := fileStore.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBundleStoreSkewedIndexBinaryFallback(t *testing.T) {
	// Construct a synthetic valid SCIONIC\x02 bundle with 600 Chunk entries
	// whose digests are heavily skewed near 0x0000... (with one at 0xfe...)
	// so uniform interpolation probes miss and exercise binary fallback
	// across multiple 8 KiB index blocks.
	mem := NewMemoryStore()
	builder := must[*Builder](t)(NewBuilderWithHash(mem, FastCDCV1, HashAlgSHA256))
	empty := must[Target](t)(builder.FileFromBytes(nil))
	root := must[Root](t)(builder.Finish(empty, ExtraData{}))
	recBytes, ok, err := mem.Get(StoredRecord, root.Hash())
	if err != nil || !ok {
		t.Fatalf("get record: ok=%v err=%v", ok, err)
	}

	var raw []byte
	raw = append(raw, BundleMagic...)
	recOff := uint64(len(raw))
	recLen := uint32(len(recBytes))
	raw = binary.BigEndian.AppendUint32(raw, recLen)
	raw = append(raw, recBytes...)

	type synthEntry struct {
		tag      byte
		digest   [32]byte
		offset   uint64
		frameLen uint32
	}
	const chunkCount = 600
	entries := make([]synthEntry, 0, 1+chunkCount)
	var recDigest [32]byte
	rootHash := root.Hash()
	copy(recDigest[:], rootHash.rawBytes())
	entries = append(entries, synthEntry{
		tag:      byte(FrameRecord),
		digest:   recDigest,
		offset:   recOff,
		frameLen: recLen,
	})

	for i := uint32(0); i < chunkCount; i++ {
		off := uint64(len(raw))
		var payload [4]byte
		binary.BigEndian.PutUint32(payload[:], i)
		frameLen := uint32(1 + len(payload))
		raw = binary.BigEndian.AppendUint32(raw, frameLen)
		raw = append(raw, byte(FrameChunk))
		raw = append(raw, payload[:]...)

		var digest [32]byte
		if i == chunkCount-1 {
			digest[0] = 0xfe
		}
		binary.BigEndian.PutUint32(digest[28:32], i*2+1)
		entries = append(entries, synthEntry{
			tag:      byte(FrameChunk),
			digest:   digest,
			offset:   off,
			frameLen: frameLen,
		})
	}

	// End-of-frames sentinel + entry_count + sorted index + 28-byte trailer.
	raw = binary.BigEndian.AppendUint32(raw, 0)
	entryCount := uint64(len(entries))
	raw = binary.BigEndian.AppendUint64(raw, entryCount)
	indexOffset := uint64(len(raw))
	for _, e := range entries {
		raw = append(raw, e.tag)
		raw = append(raw, e.digest[:]...)
		raw = binary.BigEndian.AppendUint64(raw, e.offset)
		raw = binary.BigEndian.AppendUint32(raw, e.frameLen)
	}
	raw = append(raw, HashAlgSHA256.Code(), 0, 0, 0)
	raw = binary.BigEndian.AppendUint64(raw, entryCount)
	raw = binary.BigEndian.AppendUint64(raw, indexOffset)
	raw = append(raw, BundleIndexMagic...)

	for _, tc := range []struct {
		name   string
		reader io.ReadSeeker
	}{
		{"bytes.Reader", bytes.NewReader(raw)},
		{"exactEOFReaderAt", &exactEOFReaderAt{Reader: bytes.NewReader(raw), data: raw}},
		{"readSeekerOnly", &readSeekerOnly{r: bytes.NewReader(raw)}},
	} {
		bs := must[*BundleStore](t)(NewBundleStore(tc.reader))
		for i, e := range entries[1:] {
			var wantPayload [4]byte
			binary.BigEndian.PutUint32(wantPayload[:], uint32(i))
			h := HashFromSHA256(e.digest)
			got, held, err := bs.Get(StoredChunk, h)
			if err != nil || !held {
				t.Fatalf("%s: Get(entry %d) = (%v, %v), want found", tc.name, i, held, err)
			}
			if !bytes.Equal(got, wantPayload[:]) {
				t.Fatalf("%s: Get(entry %d) payload = %x, want %x", tc.name, i, got, wantPayload)
			}
			var lentPayload []byte
			held, err = bs.Lend(StoredChunk, h, func(b []byte) error {
				lentPayload = slices.Clone(b)
				return nil
			})
			if err != nil || !held || !bytes.Equal(lentPayload, wantPayload[:]) {
				t.Fatalf("%s: Lend(entry %d) = (%x, %v, %v), want %x", tc.name, i, lentPayload, held, err, wantPayload)
			}

			// Adjacent absent key (even number immediately below odd key).
			absent := e.digest
			v := binary.BigEndian.Uint32(absent[28:32]) - 1
			binary.BigEndian.PutUint32(absent[28:32], v)
			hAbsent := HashFromSHA256(absent)
			if got, held, err := bs.Get(StoredChunk, hAbsent); err != nil || held || got != nil {
				t.Fatalf("%s: Get(adjacent absent %d) = (%v, %v, %v), want (nil, false, nil)", tc.name, i, got, held, err)
			}
		}

		// Boundary and large-gap absent keys (below all, above all, and in gap before 0xfe...).
		var loMissing, hiMissing, gapMissing [32]byte
		for i := range hiMissing {
			hiMissing[i] = 0xff
		}
		gapMissing[0] = 0xfd
		for _, digest := range [][32]byte{loMissing, hiMissing, gapMissing} {
			h := HashFromSHA256(digest)
			if got, held, err := bs.Get(StoredChunk, h); err != nil || held || got != nil {
				t.Fatalf("%s: Get(absent %x) = (%v, %v, %v), want (nil, false, nil)", tc.name, digest[:4], got, held, err)
			}
		}

		// Verify exact-EOF readExactAt contract and offset overflow rejection directly.
		var tail [BundleTrailerBytes]byte
		if err := bs.readExactAt(uint64(len(raw)-BundleTrailerBytes), tail[:], "read exact EOF"); err != nil {
			t.Fatalf("%s: exact-EOF readExactAt failed: %v", tc.name, err)
		}
		if string(tail[20:28]) != BundleIndexMagic {
			t.Fatalf("%s: exact-EOF trailer magic mismatch: %q", tc.name, tail[20:28])
		}
		var pastEOF [BundleTrailerBytes + 1]byte
		if err := bs.readExactAt(uint64(len(raw)-BundleTrailerBytes), pastEOF[:], "read past EOF"); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s: past-EOF readExactAt = %v, want ErrInvalidData", tc.name, err)
		}
		if err := bs.readExactAt(math.MaxInt64+1, tail[:1], "overflow start"); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s: overflow-start readExactAt = %v, want ErrInvalidData", tc.name, err)
		}
		if err := bs.readExactAt(math.MaxInt64, tail[:1], "overflow end"); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s: overflow-end readExactAt = %v, want ErrInvalidData", tc.name, err)
		}
	}
}

// guardedRangeReader records if any Read or ReadAt touches a forbidden byte
// range, proving oversized bundle frames are refused before their bytes are read.
type guardedRangeReader struct {
	*bytes.Reader
	forbidStart int64
	forbidEnd   int64
	touched     atomic.Bool
}

func (g *guardedRangeReader) check(start, length int64) {
	if length <= 0 {
		return
	}
	end := start + length
	if start < g.forbidEnd && end > g.forbidStart {
		g.touched.Store(true)
	}
}

func (g *guardedRangeReader) ReadAt(p []byte, off int64) (int, error) {
	g.check(off, int64(len(p)))
	return g.Reader.ReadAt(p, off)
}

func (g *guardedRangeReader) Read(p []byte) (int, error) {
	pos, _ := g.Reader.Seek(0, io.SeekCurrent)
	g.check(pos, int64(len(p)))
	return g.Reader.Read(p)
}

// noListReadStore implements Store + StoreSize and counts Get calls on lists.
type noListReadStore struct {
	*MemoryStore
	listGets atomic.Int64
}

func (s *noListReadStore) Get(kind Stored, hash Hash) ([]byte, bool, error) {
	if kind == StoredFolderList || kind == StoredFileList {
		s.listGets.Add(1)
	}
	return s.MemoryStore.Get(kind, hash)
}

func TestBundleStoreAndIntakeRejectOversizedListWithoutReadingOrDeleting(t *testing.T) {
	// Overflow-safe bound check on maxFrameLen for uint64 max listBytes.
	if maxLen, bounded := maxFrameLen(HashAlgSHA256, byte(FrameFolderList), math.MaxUint64); !bounded || maxLen != math.MaxUint64 {
		t.Fatalf("maxFrameLen(MaxUint64) = (%d, %v), want (MaxUint64, true)", maxLen, bounded)
	}

	// Part A: BundleStore refuses list index entries longer than record.Totals().ListBytes + 1
	// without reading the frame bytes.
	mem := NewMemoryStore()
	fixed := smallChunks(t)
	builder := NewBuilder(mem, fixed)
	oneFile := must[Target](t)(builder.FileFromBytes([]byte("hello")))
	root := must[Root](t)(builder.Finish(oneFile, ExtraData{}))
	recBytes, ok, err := mem.Get(StoredRecord, root.Hash())
	if err != nil || !ok {
		t.Fatalf("get record: ok=%v err=%v", ok, err)
	}
	rec := must[*Record](t)(DecodeRecord(recBytes))
	listBytes := rec.Totals().ListBytes // 36 bytes for one SHA-256 ChunkRef.
	if listBytes != 36 {
		t.Fatalf("listBytes = %d, want 36", listBytes)
	}

	var raw []byte
	raw = append(raw, BundleMagic...)
	recOff := uint64(len(raw))
	recLen := uint32(len(recBytes))
	raw = binary.BigEndian.AppendUint32(raw, recLen)
	raw = append(raw, recBytes...)

	// Frame at exact allowed bound (listBytes + 1 = 37).
	exactOff := uint64(len(raw))
	exactLen := uint32(listBytes + 1)
	raw = binary.BigEndian.AppendUint32(raw, exactLen)
	raw = append(raw, byte(FrameFileList))
	raw = append(raw, bytes.Repeat([]byte{0x11}, int(listBytes))...)

	// Oversized frames (listBytes + 2 = 38) inside a forbidden read range.
	forbidStart := int64(len(raw))
	overFileOff := uint64(len(raw))
	overLen := uint32(listBytes + 2)
	raw = binary.BigEndian.AppendUint32(raw, overLen)
	raw = append(raw, byte(FrameFileList))
	raw = append(raw, bytes.Repeat([]byte{0x22}, int(listBytes+1))...)

	overFolderOff := uint64(len(raw))
	raw = binary.BigEndian.AppendUint32(raw, overLen)
	raw = append(raw, byte(FrameFolderList))
	raw = append(raw, bytes.Repeat([]byte{0x33}, int(listBytes+1))...)
	forbidEnd := int64(len(raw))

	exactDigest := SHA256([]byte("exact-file-list"))
	overFileDigest := SHA256([]byte("over-file-list"))
	overFolderDigest := SHA256([]byte("over-folder-list"))
	// Ensure exactDigest and overFileDigest are sorted strictly ascending.
	if exactDigest.Compare(overFileDigest) > 0 {
		exactDigest, overFileDigest = overFileDigest, exactDigest
	}

	type idxRow struct {
		tag      byte
		digest   Hash
		offset   uint64
		frameLen uint32
	}
	rows := []idxRow{
		{byte(FrameRecord), root.Hash(), recOff, recLen},
		{byte(FrameFileList), exactDigest, exactOff, exactLen},
		{byte(FrameFileList), overFileDigest, overFileOff, overLen},
		{byte(FrameFolderList), overFolderDigest, overFolderOff, overLen},
	}

	raw = binary.BigEndian.AppendUint32(raw, 0)
	entryCount := uint64(len(rows))
	raw = binary.BigEndian.AppendUint64(raw, entryCount)
	indexOffset := uint64(len(raw))
	for _, row := range rows {
		raw = append(raw, row.tag)
		raw = append(raw, row.digest.rawBytes()...)
		raw = binary.BigEndian.AppendUint64(raw, row.offset)
		raw = binary.BigEndian.AppendUint32(raw, row.frameLen)
	}
	raw = append(raw, HashAlgSHA256.Code(), 0, 0, 0)
	raw = binary.BigEndian.AppendUint64(raw, entryCount)
	raw = binary.BigEndian.AppendUint64(raw, indexOffset)
	raw = append(raw, BundleIndexMagic...)

	guarded := &guardedRangeReader{
		Reader:      bytes.NewReader(raw),
		forbidStart: forbidStart,
		forbidEnd:   forbidEnd,
	}
	bs := must[*BundleStore](t)(NewBundleStore(guarded))
	defer bs.Close()

	// Exact-bound list entry succeeds on Size.
	if gotSize, held, err := bs.Size(StoredFileList, exactDigest); err != nil || !held || gotSize != listBytes {
		t.Fatalf("Size(exact) = (%d, %v, %v), want (%d, true, nil)", gotSize, held, err, listBytes)
	}
	// Oversized file list and folder list are rejected before any frame bytes are read.
	for _, tc := range []struct {
		name   string
		kind   Stored
		digest Hash
	}{
		{"oversized file list", StoredFileList, overFileDigest},
		{"oversized folder list", StoredFolderList, overFolderDigest},
	} {
		if _, _, err := bs.Size(tc.kind, tc.digest); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s Size = %v, want ErrInvalidData", tc.name, err)
		}
		if _, err := bs.Has(tc.kind, tc.digest); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s Has = %v, want ErrInvalidData", tc.name, err)
		}
		if _, _, err := bs.Get(tc.kind, tc.digest); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s Get = %v, want ErrInvalidData", tc.name, err)
		}
		if _, err := bs.Lend(tc.kind, tc.digest, func([]byte) error { return nil }); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s Lend = %v, want ErrInvalidData", tc.name, err)
		}
	}
	if guarded.touched.Load() {
		t.Fatal("BundleStore read bytes from an oversized list frame")
	}

	// Part B: Intake.drain rejects oversized stored lists against record.Totals().ListBytes
	// without reading them (when StoreSize is available) and without deleting sound lists.
	base := NewMemoryStore()
	b := NewBuilder(base, fixed)
	soundFile := must[Target](t)(b.FileFromBytes(corpusBytes("two-chunk-sound-file", 32))) // 2 chunks -> 72 bytes list
	soundFolder := must[Target](t)(b.Folder([]Entry{
		plainEntry(t, "a.bin", soundFile),
		plainEntry(t, "b.bin", soundFile),
	}))
	soundFolderBytes, ok, err := base.Get(StoredFolderList, soundFolder.Hash)
	if err != nil || !ok || len(soundFolderBytes) == 0 {
		t.Fatalf("missing sound folder list: ok=%v err=%v", ok, err)
	}
	soundFileBytes, ok, err := base.Get(StoredFileList, soundFile.Hash)
	if err != nil || !ok || len(soundFileBytes) != 72 {
		t.Fatalf("missing sound file list: ok=%v len=%d err=%v", ok, len(soundFileBytes), err)
	}

	forgedFolderRec := must[*Record](t)(NewRecord(soundFolder, Totals{Chunks: 0, ChunkBytes: 0, ListBytes: 0}, fixed, ExtraData{}))
	forgedFolderRoot := forgedFolderRec.Root()
	if err := base.Put(StoredRecord, forgedFolderRoot.Hash(), forgedFolderRec.Encode()); err != nil {
		t.Fatal(err)
	}
	forgedFileRec := must[*Record](t)(NewRecord(soundFile, Totals{Chunks: 1, ChunkBytes: 16, ListBytes: 36}, fixed, ExtraData{}))
	forgedFileRoot := forgedFileRec.Root()
	if err := base.Put(StoredRecord, forgedFileRoot.Hash(), forgedFileRec.Encode()); err != nil {
		t.Fatal(err)
	}

	wrapped := &noListReadStore{MemoryStore: base}
	for _, tc := range []struct {
		name     string
		root     Root
		kind     Stored
		hash     Hash
		wantKeep []byte
		expected uint64
		actual   uint64
	}{
		{"folder list", forgedFolderRoot, StoredFolderList, soundFolder.Hash, soundFolderBytes, 0, uint64(len(soundFolderBytes))},
		{"file list", forgedFileRoot, StoredFileList, soundFile.Hash, soundFileBytes, 36, uint64(len(soundFileBytes))},
	} {
		for _, fn := range []struct {
			label string
			run   func(Store) error
		}{
			{"VerifyWith(DiscardDamaged)", func(st Store) error {
				_, err := VerifyWith(st, tc.root, VerifyOptions{DiscardDamaged: true, AllowFixedChunking: true})
				return err
			}},
			{"NewIntakeWith", func(st Store) error {
				_, err := NewIntakeWith(st, tc.root, IntakeOptions{AllowFixedChunking: true})
				return err
			}},
		} {
			err := fn.run(wrapped)
			var told *Error
			if !errors.Is(err, ErrTotalsMismatch) || !errors.As(err, &told) || told.What != "list bytes" || told.Expected != tc.expected || told.Actual != tc.actual {
				t.Fatalf("%s via %s = %v, want ErrTotalsMismatch(list bytes %d vs %d)", tc.name, fn.label, err, tc.expected, tc.actual)
			}
			// Also verify plain Store without StoreSize behaves identically and preserves sound lists.
			if err := fn.run(plainStore{base}); !errors.Is(err, ErrTotalsMismatch) {
				t.Fatalf("%s plainStore via %s = %v, want ErrTotalsMismatch", tc.name, fn.label, err)
			}
		}
		kept, held, err := base.Get(tc.kind, tc.hash)
		if err != nil || !held || !bytes.Equal(kept, tc.wantKeep) {
			t.Fatalf("%s was harmed or removed from shared store: held=%v err=%v", tc.name, held, err)
		}
	}
	if got := wrapped.listGets.Load(); got != 0 {
		t.Fatalf("Intake.drain called Get %d times on oversized lists, want 0", got)
	}
}

func TestBundleStoreCloseInvalidatesRecordAndCachedIndexBlocks(t *testing.T) {
	source := NewMemoryStore()
	builder := NewBuilder(source, FastCDCV1)
	fileTarget := must[Target](t)(builder.FileFromBytes([]byte("close invalidates cached lookups")))
	top := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "note.txt", fileTarget)}))
	root := must[Root](t)(builder.Finish(top, ExtraData{}))
	fileList := must[*FileList](t)(FileOf(source, fileTarget))
	chunkHash := fileList.Items()[0].Hash

	path := filepath.Join(t.TempDir(), "close-test.bundle")
	out := must[*os.File](t)(os.Create(path))
	if err := Export(source, root, out); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	raw := must[[]byte](t)(os.ReadFile(path))

	cases := []struct {
		name string
		open func() *BundleStore
	}{
		{"OpenBundleStore", func() *BundleStore { return must[*BundleStore](t)(OpenBundleStore(path)) }},
		{"NewBundleStore(ReaderAt)", func() *BundleStore { return must[*BundleStore](t)(NewBundleStore(bytes.NewReader(raw))) }},
		{"NewBundleStore(ReadSeekerOnly)", func() *BundleStore {
			return must[*BundleStore](t)(NewBundleStore(&readSeekerOnly{r: bytes.NewReader(raw)}))
		}},
	}

	targets := []struct {
		label string
		kind  Stored
		hash  Hash
	}{
		{"record", StoredRecord, root.Hash()},
		{"folder list", StoredFolderList, top.Hash},
		{"file list", StoredFileList, fileTarget.Hash},
		{"chunk", StoredChunk, chunkHash},
		{"missing", StoredChunk, SHA256([]byte("not-present"))},
		{"other alg", StoredChunk, HashOf(HashAlgSHA3_512, []byte("other"))},
	}

	for _, tc := range cases {
		bs := tc.open()

		// Warm up both splits and indexCache before closing.
		for _, item := range targets[:4] {
			if _, held, err := bs.Size(item.kind, item.hash); err != nil || !held {
				t.Fatalf("%s pre-close Size(%s) = (%v, %v)", tc.name, item.label, held, err)
			}
			if held, err := bs.Has(item.kind, item.hash); err != nil || !held {
				t.Fatalf("%s pre-close Has(%s) = (%v, %v)", tc.name, item.label, held, err)
			}
			if _, held, err := bs.Get(item.kind, item.hash); err != nil || !held {
				t.Fatalf("%s pre-close Get(%s) = (%v, %v)", tc.name, item.label, held, err)
			}
		}
		if bs.splits.Load() == nil {
			t.Fatalf("%s: splits not populated before Close", tc.name)
		}
		cachedBefore := false
		for i := range bs.indexCache {
			if bs.indexCache[i].Load() != nil {
				cachedBefore = true
				break
			}
		}
		if !cachedBefore {
			t.Fatalf("%s: indexCache not populated before Close", tc.name)
		}

		// Close (twice, verifying idempotency) must clear caches and invalidate all lookups.
		if err := bs.Close(); err != nil {
			t.Fatalf("%s Close #1: %v", tc.name, err)
		}
		if err := bs.Close(); err != nil {
			t.Fatalf("%s Close #2: %v", tc.name, err)
		}
		if bs.splits.Load() != nil {
			t.Fatalf("%s: splits not cleared by Close", tc.name)
		}
		for i := range bs.indexCache {
			if bs.indexCache[i].Load() != nil {
				t.Fatalf("%s: indexCache[%d] not cleared by Close", tc.name, i)
			}
		}

		for _, item := range targets {
			if _, _, err := bs.Size(item.kind, item.hash); !errors.Is(err, os.ErrClosed) || !errors.Is(err, ErrStream) {
				t.Fatalf("%s post-close Size(%s) = %v, want os.ErrClosed + ErrStream", tc.name, item.label, err)
			}
			if _, err := bs.Has(item.kind, item.hash); !errors.Is(err, os.ErrClosed) || !errors.Is(err, ErrStream) {
				t.Fatalf("%s post-close Has(%s) = %v, want os.ErrClosed + ErrStream", tc.name, item.label, err)
			}
			if _, _, err := bs.Get(item.kind, item.hash); !errors.Is(err, os.ErrClosed) || !errors.Is(err, ErrStream) {
				t.Fatalf("%s post-close Get(%s) = %v, want os.ErrClosed + ErrStream", tc.name, item.label, err)
			}
			if _, err := bs.Lend(item.kind, item.hash, func([]byte) error { return nil }); !errors.Is(err, os.ErrClosed) || !errors.Is(err, ErrStream) {
				t.Fatalf("%s post-close Lend(%s) = %v, want os.ErrClosed + ErrStream", tc.name, item.label, err)
			}
		}
	}
}
