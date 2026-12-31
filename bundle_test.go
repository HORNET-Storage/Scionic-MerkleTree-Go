package scionic

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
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
