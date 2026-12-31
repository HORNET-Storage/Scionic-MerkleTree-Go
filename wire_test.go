package scionic

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"slices"
	"testing"
)

// What goes between two peers: requests, frames, and frames on a stream.

func everyRequest(alg HashAlg) []Request {
	hash := HashOf(alg, []byte("x"))
	return []Request{
		RequestRecord(RootFromHash(hash)),
		RequestFolder(hash),
		RequestFolderBranch(hash, 3, 9),
		RequestFolderName(hash, "model.safetensors"),
		RequestFile(hash),
		RequestFileBranch(hash, 100, 100),
		RequestFileBytes(hash, 500<<30, 1<<30),
		RequestChunks(hash, 100, 101),
		RequestChunk(hash),
		RequestHave(hash),
	}
}

func TestEveryRequestReadsBackAndIsReadInOneWayOnly(t *testing.T) {
	if BundleMagic != "SCIONIC\x02" || BundleIndexMagic != "SCIONIDX" || BundleTrailerBytes != 28 ||
		bundleEntryBytes(HashAlgSHA256) != 45 || bundleEntryBytes(HashAlgSHA3_512) != 77 {
		t.Fatalf("bundle constants wrong: %q %q %d", BundleMagic, BundleIndexMagic, BundleTrailerBytes)
	}
	for _, alg := range bothAlgs {
		var tags []byte
		for _, request := range everyRequest(alg) {
			encoded := request.Encode()
			if encoded[1] != alg.Code() {
				t.Fatalf("%s %+v: alg byte is %#x", alg, request, encoded[1])
			}
			if read, err := DecodeRequest(encoded); err != nil || read != request || !bytes.Equal(read.Encode(), encoded) {
				t.Fatalf("%s %+v does not read back: %v", alg, request, err)
			}
			for cut := range len(encoded) {
				_, err := DecodeRequest(encoded[:cut])
				refuses(t, fmt.Sprintf("%s %+v cut at %d", alg, request, cut), err)
			}
			_, err := DecodeRequest(joined(encoded, []byte{0}))
			refuses(t, fmt.Sprintf("%s %+v with a byte after it", alg, request), err)
			if len(encoded) > MaxRequestBytes {
				t.Fatalf("%s %+v takes %d bytes", alg, request, len(encoded))
			}
			// Every byte of a request is part of what it asks: no two requests
			// read as one.
			for at := range encoded {
				changed := slices.Clone(encoded)
				changed[at] ^= 0x01
				if read, err := DecodeRequest(changed); err == nil && read == request {
					t.Fatalf("%s %+v with byte %d changed is read as the same request", alg, request, at)
				}
			}
			tags = append(tags, encoded[0])
		}
		if !bytes.Equal(tags, []byte{0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39}) {
			t.Fatalf("%s: the requests start with % x", alg, tags)
		}
		// "Chunks 100 to 200 of this file" is 14 + L bytes (46 for SHA-256, 78 for SHA3-512).
		if length := len(everyRequest(alg)[7].Encode()); length != 14+alg.DigestLen() {
			t.Fatalf("%s: RequestChunks took %d bytes", alg, length)
		}
	}
	// The longest request there can be asks for the longest name under SHA3-512 (323 bytes).
	longest := RequestFolderName(SHA3_512([]byte("x")), string(bytes.Repeat([]byte{'n'}, MaxNameBytes)))
	if encoded := longest.Encode(); len(encoded) != MaxRequestBytes {
		t.Fatalf("longest request took %d bytes, want %d", len(encoded), MaxRequestBytes)
	} else if read, err := DecodeRequest(encoded); err != nil || read != longest {
		t.Fatal(err)
	}
}

func TestARequestForNothingOrForANameNoFolderHoldsIsRefused(t *testing.T) {
	for _, alg := range bothAlgs {
		hash := HashOf(alg, []byte("x"))
		prefix := func(tag byte) []byte { return joined([]byte{tag, alg.Code()}, hash.Bytes()) }
		ranged := func(tag byte, start uint64, count uint32) error {
			_, err := DecodeRequest(joined(prefix(tag), be64(start), be32(count)))
			return err
		}
		for _, tag := range []byte{0x32, 0x35, 0x37} {
			takes(t, fmt.Sprintf("%s request %#x for one item", alg, tag), ranged(tag, 0, 1))
			takes(t, fmt.Sprintf("%s request %#x for the last place there can be", alg, tag), ranged(tag, MaxListItems-1, 1))
			takes(t, fmt.Sprintf("%s request %#x for as many items as a number holds", alg, tag), ranged(tag, 0, math.MaxUint32))
			refuses(t, fmt.Sprintf("%s request %#x for no items", alg, tag), ranged(tag, 0, 0))
			refuses(t, fmt.Sprintf("%s request %#x beyond any list", alg, tag), ranged(tag, MaxListItems, 1))
			refuses(t, fmt.Sprintf("%s request %#x at the widest place", alg, tag), ranged(tag, math.MaxUint64, 1))
		}
		named := func(name string) error {
			_, err := DecodeRequest(joined(prefix(0x33), be16(len(name)), []byte(name)))
			return err
		}
		takes(t, fmt.Sprintf("%s a request for a name", alg), named("a"))
		for _, name := range []string{"", ".", "..", "a/b", "a\x00", "\xff", string(bytes.Repeat([]byte{'n'}, MaxNameBytes+1))} {
			refuses(t, fmt.Sprintf("%s a request for the name %q", alg, name), named(name))
		}
		stretch := func(offset, length uint64) error {
			_, err := DecodeRequest(joined(prefix(0x36), be64(offset), be64(length)))
			return err
		}
		takes(t, fmt.Sprintf("%s a request for one byte", alg), stretch(0, 1))
		takes(t, fmt.Sprintf("%s a request for the last byte a number reaches", alg), stretch(math.MaxUint64-1, 1))
		refuses(t, fmt.Sprintf("%s a request for no bytes", alg), stretch(0, 0))
		refuses(t, fmt.Sprintf("%s a request for bytes beyond any file", alg), stretch(math.MaxUint64, 1))
		refuses(t, fmt.Sprintf("%s a request for bytes that wrap around", alg), stretch(2, math.MaxUint64))
		for _, tag := range []byte{0x00, 0x20, 0x2f, 0x3a, 0xff} {
			_, err := DecodeRequest(prefix(tag))
			refuses(t, fmt.Sprintf("%s a request of the unknown kind %#x", alg, tag), err)
		}
	}
	// Unknown hash algorithm codes are refused in requests.
	for _, badAlg := range []byte{0x00, 0x11, 0x13, 0x16, 0x1e, 0xff} {
		_, err := DecodeRequest(joined([]byte{0x30, badAlg}, make([]byte, 32)))
		refuses(t, fmt.Sprintf("request with unknown alg %#x (32 bytes)", badAlg), err)
		_, err = DecodeRequest(joined([]byte{0x30, badAlg}, make([]byte, 64)))
		refuses(t, fmt.Sprintf("request with unknown alg %#x (64 bytes)", badAlg), err)
	}
}

func TestAMapOfHeldChunksHasOneBitAChunk(t *testing.T) {
	held := must[*HaveMap](t)(NewHaveMap(11))
	if length := len(held.Encode()); length != 8+2 {
		t.Fatal(length)
	}
	for _, index := range []uint64{0, 3, 10} {
		takes(t, fmt.Sprintf("chunk %d", index), held.Set(index))
	}
	refuses(t, "a chunk after the last", held.Set(11))
	refuses(t, "a chunk at the widest place", held.Set(math.MaxUint64))
	var set []uint64
	for index := range uint64(16) {
		if held.Get(index) {
			set = append(set, index)
		}
	}
	if held.Held() != 3 || held.Count() != 11 || !slices.Equal(set, []uint64{0, 3, 10}) || held.Get(math.MaxUint64) {
		t.Fatalf("%d chunks are held: %v", held.Held(), set)
	}
	encoded := held.Encode()
	if !bytes.Equal(encoded[8:], []byte{0b1001_0000, 0b0010_0000}) {
		t.Fatalf("the map is written % 08b", encoded[8:])
	}
	if read := must[*HaveMap](t)(DecodeHaveMap(encoded)); !bytes.Equal(read.Encode(), encoded) || read.Held() != 3 {
		t.Fatal("a map does not read back")
	}
	// A bit past the count, a byte too many and a byte too few.
	past := slices.Clone(encoded)
	past[9] |= 0b0001_0000
	_, err := DecodeHaveMap(past)
	refuses(t, "a bit past the count", err)
	_, err = DecodeHaveMap(joined(encoded, []byte{0}))
	refuses(t, "a byte too many", err)
	_, err = DecodeHaveMap(encoded[:9])
	refuses(t, "a byte too few", err)
	_, err = DecodeHaveMap(encoded[:7])
	refuses(t, "half a count", err)
	_, err = DecodeHaveMap(be64(MaxListItems + 1))
	refuses(t, "a map for more chunks than a file can have", err)
	_, err = NewHaveMap(MaxListItems + 1)
	refuses(t, "a new map for more chunks than a file can have", err)
	// A terabyte file's map is about 60 KB.
	if length := len(must[*HaveMap](t)(NewHaveMap(500_000)).Encode()); length != 8+62_500 {
		t.Fatal(length)
	}
	for _, count := range []uint64{0, 1, 7, 8, 9} {
		empty := must[*HaveMap](t)(NewHaveMap(count))
		if read := must[*HaveMap](t)(DecodeHaveMap(empty.Encode())); read.Count() != count || read.Held() != 0 {
			t.Fatalf("a map of %d chunks reads back as one of %d", count, read.Count())
		}
		// Every chunk of it can be held, and then every bit is set.
		for index := range count {
			takes(t, "a chunk", empty.Set(index))
		}
		if read := must[*HaveMap](t)(DecodeHaveMap(empty.Encode())); read.Held() != count {
			t.Fatalf("a full map of %d chunks holds %d", count, read.Held())
		}
	}
}

func TestFramesAreToldApartByTheirFirstByte(t *testing.T) {
	if frame := must[Frame](t)(DecodeFrame(ChunkFrame([]byte("abc")))); frame.Kind != FrameChunk || string(frame.Bytes) != "abc" {
		t.Fatalf("a chunk: %+v", frame)
	}
	list := bytes.Repeat([]byte{7}, 36)
	if frame := must[Frame](t)(DecodeFrame(FileListFrame(list))); frame.Kind != FrameFileList || !bytes.Equal(frame.Bytes, list) {
		t.Fatalf("a file's list: %+v", frame)
	}
	if frame := must[Frame](t)(DecodeFrame(FolderListFrame(nil))); frame.Kind != FrameFolderList || len(frame.Bytes) != 0 {
		t.Fatalf("a folder's list: %+v", frame)
	}
	for _, why := range []Refusal{RefusalNotHeld, RefusalOutOfRange, RefusalNotSupported} {
		if frame := must[Frame](t)(DecodeFrame(RefusedFrame(why))); frame.Kind != FrameRefused || frame.Refusal != why {
			t.Fatalf("a refusal: %+v", frame)
		}
	}
	if RefusalNotSupported.String() != "not supported" {
		t.Fatalf("RefusalNotSupported.String() = %q", RefusalNotSupported.String())
	}
	held := must[*HaveMap](t)(NewHaveMap(3))
	takes(t, "a chunk", held.Set(1))
	if frame := must[Frame](t)(DecodeFrame(HaveFrame(held))); frame.Kind != FrameHave || !bytes.Equal(frame.Have.Encode(), held.Encode()) {
		t.Fatalf("a map of held chunks: %+v", frame)
	}
	if frame := must[Frame](t)(DecodeFrame([]byte{0x20, 0x12, 1})); frame.Kind != FrameRecord || !bytes.Equal(frame.Bytes, []byte{0x20, 0x12, 1}) {
		t.Fatalf("a record: %+v", frame)
	}
	fileBranch := must[*FileBranch](t)(must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 4), chunkOf(2, 4), chunkOf(3, 4)})).Open(1, 2))
	if frame := must[Frame](t)(DecodeFrame(FileBranchFrame(fileBranch))); frame.Kind != FrameFileBranch || !bytes.Equal(frame.FileBranch.Encode(), fileBranch.Encode()) {
		t.Fatalf("a branch of a file's list: %+v", frame)
	}
	folderBranch := must[*FolderBranch](t)(folderNamed(t, "a", "b", "c").Open(1, 2))
	if frame := must[Frame](t)(DecodeFrame(FolderBranchFrame(folderBranch))); frame.Kind != FrameFolderBranch || !bytes.Equal(frame.FolderBranch.Encode(), folderBranch.Encode()) {
		t.Fatalf("a branch of a folder's list: %+v", frame)
	}
	// Every kind of frame has a first byte of its own.
	first := []byte{
		ChunkFrame([]byte("abc"))[0], FileListFrame(list)[0], FolderListFrame(nil)[0], RefusedFrame(RefusalNotHeld)[0],
		HaveFrame(held)[0], FileBranchFrame(fileBranch)[0], FolderBranchFrame(folderBranch)[0], 0x20,
	}
	slices.Sort(first)
	if !bytes.Equal(first, []byte{0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27}) {
		t.Fatalf("the frames start with % x", first)
	}
	for _, bad := range [][]byte{{}, {0x25}, {0x27}, {0x27, 0}, {0x27, 4}, {0x27, 1, 1}, {0x28}, {0x1f}, {0x23}, {0x24}, {0x26}, {0x30}, {0xff}} {
		_, err := DecodeFrame(bad)
		refuses(t, fmt.Sprintf("the frame % x", bad), err)
	}
	_, err := DecodeFrame(ChunkFrame(make([]byte, MaxChunkBytes+1)))
	refuses(t, "a chunk of more than 8 MiB", err)
	_, err = DecodeFrame(ChunkFrame(make([]byte, MaxChunkBytes)))
	takes(t, "a chunk of 8 MiB", err)
}

// failingReader gives an error of its own after its bytes.
type failingReader struct {
	content []byte
}

var errFailingReader = errors.New("this reader fails")

func (r *failingReader) Read(out []byte) (int, error) {
	if len(r.content) == 0 {
		return 0, errFailingReader
	}
	count := copy(out, r.content)
	r.content = r.content[count:]
	return count, nil
}

func TestFramesGoThroughAStreamWholeOrNotAtAll(t *testing.T) {
	var stream bytes.Buffer
	takes(t, "a frame", WriteFrame(&stream, []byte("one")))
	takes(t, "a frame", WriteFrame(&stream, []byte("three")))
	written := stream.Bytes()
	if !bytes.Equal(written, joined(be32(3), []byte("one"), be32(5), []byte("three"))) {
		t.Fatalf("the stream holds % x", written)
	}
	input := bytes.NewReader(written)
	for _, want := range []string{"one", "three"} {
		if frame := must[[]byte](t)(ReadFrame(input, 16)); string(frame) != want {
			t.Fatalf("%q was read as %q", want, frame)
		}
	}
	// Between two frames a stream may end, and that is told apart from
	// every failure.
	if _, err := ReadFrame(input, 16); err != io.EOF {
		t.Fatalf("the end of the stream: %v", err)
	}
	// A frame over the limit is refused before it is read.
	input = bytes.NewReader(written)
	if _, err := ReadFrame(input, 2); !limitExceededWith(err, 2, 3) || input.Len() != len(written)-4 {
		t.Fatalf("a frame over the limit: %v, with %d bytes left", err, input.Len())
	}
	if _, err := ReadFrame(bytes.NewReader(written), -1); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("a limit below nothing: %v", err)
	}
	if frame := must[[]byte](t)(ReadFrame(bytes.NewReader(written), 3)); string(frame) != "one" {
		t.Fatal("a frame of exactly the limit was refused")
	}
	// A stream that ends inside a length or inside a frame.
	for _, cut := range []int{1, 3, 5, 6} {
		_, err := ReadFrame(bytes.NewReader(written[:cut]), 16)
		if err == nil || err == io.EOF || !errors.Is(err, ErrInvalidData) {
			t.Fatalf("a stream cut at %d: %v", cut, err)
		}
	}
	// A frame of no bytes is no frame.
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 0}), 16); err == nil || err == io.EOF {
		t.Fatalf("a frame of no bytes: %v", err)
	}
	// A stream that fails is told as it failed, wherever it fails.
	for _, cut := range []int{0, 2, 4, 6} {
		_, err := ReadFrame(&failingReader{content: written[:cut]}, 16)
		if !errors.Is(err, ErrStream) || !errors.Is(err, errFailingReader) {
			t.Fatalf("a stream that fails after %d bytes: %v", cut, err)
		}
	}
	for _, left := range []int{0, 2, 4, 6} {
		err := WriteFrame(&brokenWriter{left: left}, []byte("three"))
		if !errors.Is(err, ErrStream) || !errors.Is(err, errBrokenWriter) {
			t.Fatalf("a writer that fails after %d bytes: %v", left, err)
		}
	}
	// A stream that claims a long frame and sends none of it costs its
	// reader a step or two of memory, however long the frame is said to be.
	claimed := bytes.NewReader(joined(be32(1<<30), make([]byte, 10)))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ReadFrame(claimed, 1<<30)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrInvalidData) {
		t.Fatalf("a frame that never comes: %v", err)
	}
	if set := after.TotalAlloc - before.TotalAlloc; set > 8*readStepBytes {
		t.Fatalf("a frame of a gigabyte that never came had %d bytes set aside for it", set)
	}
}
