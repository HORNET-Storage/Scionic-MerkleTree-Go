package scionic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// What a tree is made of, held to the bytes the format names, and read
// strictly.

// chunkOf is an item of a file's list for tests: a hash that follows from a
// number, and a length.
func chunkOf(seed byte, length uint32) ChunkRef {
	return chunkOfAlg(HashAlgSHA256, seed, length)
}

func chunkOfAlg(alg HashAlg, seed byte, length uint32) ChunkRef {
	return ChunkRef{Hash: HashOf(alg, []byte{seed}), Length: length}
}

// smallFile is a file of one chunk.
func smallFile(t *testing.T, seed byte) Target {
	t.Helper()
	return smallFileAlg(t, HashAlgSHA256, seed)
}

func smallFileAlg(t *testing.T, alg HashAlg, seed byte) Target {
	t.Helper()
	return must[*FileList](t)(NewFileList(alg, []ChunkRef{chunkOfAlg(alg, seed, uint32(seed)+1)})).Target()
}

// folderNamed is a folder with a small file under each of these names.
func folderNamed(t *testing.T, names ...string) *FolderList {
	t.Helper()
	return folderNamedAlg(t, HashAlgSHA256, names...)
}

func folderNamedAlg(t *testing.T, alg HashAlg, names ...string) *FolderList {
	t.Helper()
	entries := make([]Entry, len(names))
	for index, name := range names {
		entries[index] = plainEntry(t, name, smallFileAlg(t, alg, byte(index)))
	}
	return must[*FolderList](t)(NewFolderList(alg, entries))
}

// entryBytes is an entry's bytes, written by hand.
func entryBytes(kind byte, size uint64, hash Hash, name string, extra []byte) []byte {
	return joined([]byte{kind}, be64(size), hash.Bytes(), be16(len(name)), []byte(name), extra)
}

var noExtra = []byte{0, 0}

// refuses fails the test when something that must be refused is taken.
func refuses(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s was not refused", what)
	}
}

// takes fails the test when something that must be taken is refused.
func takes(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s was refused: %v", what, err)
	}
}

func TestEveryHashCoversExactlyTheBytesTheFormatNames(t *testing.T) {
	for _, alg := range bothAlgs {
		// A file's list item, and its leaf.
		first, second := chunkOfAlg(alg, 1, 5), chunkOfAlg(alg, 2, 7)
		item := joined(first.Hash.Bytes(), be32(5))
		one := must[*FileList](t)(NewFileList(alg, []ChunkRef{first}))
		if !bytes.Equal(one.Encode(), item) {
			t.Fatalf("%s: a file's list of one item is not that item's bytes", alg)
		}
		firstLeaf := oracleDigest(alg, []byte{0x00}, item)
		if first.Leaf() != (Node{Hash: firstLeaf, Size: 5}) {
			t.Fatalf("%s: an item's leaf is not the hash of its mark and its bytes", alg)
		}
		// A file of one chunk: the leaf is the top of its list.
		if one.Hash() != oracleDigest(alg, []byte{0x10}, be64(1), be64(5), firstLeaf.Bytes()) {
			t.Fatalf("%s: a file of one chunk is not hashed as the format says", alg)
		}
		// A file of two chunks: the top is a fork over the two leaves.
		secondLeaf := second.Leaf().Hash
		top := oracleDigest(alg, []byte{0x01}, firstLeaf.Bytes(), be64(5), be64(1), secondLeaf.Bytes(), be64(7), be64(1))
		two := must[*FileList](t)(NewFileList(alg, []ChunkRef{first, second}))
		twoHash := two.Hash()
		if two.Size() != 12 || twoHash != oracleDigest(alg, []byte{0x10}, be64(2), be64(12), top.Bytes()) {
			t.Fatalf("%s: a file of two chunks is not hashed as the format says", alg)
		}
		// An entry with extra data, and its leaf.
		extra := must[ExtraData](t)(ExtraData{}.WithText("mode", "644"))
		extra = must[ExtraData](t)(extra.With("a", []byte{0xff}))
		named := must[Entry](t)(NewEntry("b.txt", two.Target(), extra))
		extraBytes := joined([]byte{0, 2}, []byte{0, 1, 'a', 0, 1, 0xff}, []byte{0, 4, 'm', 'o', 'd', 'e', 0, 3, '6', '4', '4'})
		namedBytes := entryBytes(1, 12, twoHash, "b.txt", extraBytes)
		if !bytes.Equal(named.appendTo(nil), namedBytes) || named.EncodedLen() != len(namedBytes) {
			t.Fatalf("%s: an entry is not written as the format says", alg)
		}
		namedLeaf := oracleDigest(alg, []byte{0x02}, namedBytes)
		if named.Leaf() != (Node{Hash: namedLeaf, Size: 12}) {
			t.Fatalf("%s: an entry's leaf is not the hash of its mark and its bytes", alg)
		}
		// A folder of an empty folder and that file.
		empty := must[*FolderList](t)(NewFolderList(alg, nil))
		emptyHash := empty.Hash()
		if emptyHash != oracleDigest(alg, []byte{0x11}, be64(0), be64(0), make([]byte, alg.DigestLen())) {
			t.Fatalf("%s: the empty folder is not hashed as the format says", alg)
		}
		inner := plainEntry(t, "a", empty.Target())
		innerBytes := entryBytes(2, 0, emptyHash, "a", noExtra)
		innerLeaf := oracleDigest(alg, []byte{0x02}, innerBytes)
		both := must[*FolderList](t)(NewFolderList(alg, []Entry{inner, named}))
		if !bytes.Equal(both.Encode(), joined(innerBytes, namedBytes)) || both.EncodedLen() != uint64(len(innerBytes)+len(namedBytes)) {
			t.Fatalf("%s: a folder's list is not its entries' bytes, one after another", alg)
		}
		folderTop := oracleDigest(alg, []byte{0x03}, innerLeaf.Bytes(), be64(0), be64(1), namedLeaf.Bytes(), be64(12), be64(1), []byte("b.txt"))
		bothHash := both.Hash()
		if bothHash != oracleDigest(alg, []byte{0x11}, be64(2), be64(12), folderTop.Bytes()) {
			t.Fatalf("%s: a folder of two entries is not hashed as the format says", alg)
		}
		// The record, and the root.
		totals := Totals{Chunks: 2, ChunkBytes: 12, ListBytes: 2*uint64(alg.ListItemBytes()) + both.EncodedLen()}
		record := must[*Record](t)(NewRecord(both.Target(), totals, must[Chunking](t)(FixedChunking(5)), ExtraData{}))
		recordBytes := joined([]byte{0x20, alg.Code(), 2}, be64(12), bothHash.Bytes(), be64(2), be64(12), be64(totals.ListBytes),
			[]byte{0, 1, 0, 8}, []byte("chunking"), []byte{0, 7}, []byte("fixed-5"))
		if !bytes.Equal(record.Encode(), recordBytes) || record.Root().Hash() != HashOf(alg, recordBytes) || record.Alg() != alg {
			t.Fatalf("%s: a record is not written as the format says, or its root is not its hash", alg)
		}
		read := must[*Record](t)(DecodeRecord(recordBytes))
		if !bytes.Equal(read.Encode(), recordBytes) || read.Top() != both.Target() || read.Totals() != totals || read.Chunking() != record.Chunking() || read.Alg() != alg {
			t.Fatalf("%s: a record does not read back", alg)
		}
	}
}

func TestTheSameThingHasTheSameHashWhereverItIs(t *testing.T) {
	// A file's hash covers its chunks, and nothing about where it sits.
	list := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 5), chunkOf(2, 7), chunkOf(1, 5)}))
	here := must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "a.bin", list.Target())}))
	there := must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "other", smallFile(t, 9)), plainEntry(t, "renamed.bin", list.Target())}))
	if here.Entries()[0].Hash() != there.Entries()[1].Hash() || here.Hash() == there.Hash() {
		t.Fatal("a file under another name, in another folder, is another file")
	}
	// A folder's hash covers its entries, and no name for itself.
	outer := must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "one", here.Target()), plainEntry(t, "two", here.Target())}))
	if outer.Entries()[0].Hash() != outer.Entries()[1].Hash() || outer.Size() != 2*here.Size() {
		t.Fatal("a folder under two names is two folders")
	}
	// Every empty file is one file (per algorithm), and it is not the empty folder.
	for _, alg := range bothAlgs {
		emptyFile := must[*FileList](t)(NewFileList(alg, nil))
		readEmpty := must[*FileList](t)(DecodeFileList(alg, nil))
		if emptyFile.Hash() != FileHash(0, 0, ZeroHash(alg)) || readEmpty.Hash() != emptyFile.Hash() || readEmpty.Count() != 0 || emptyFile.Size() != 0 {
			t.Fatalf("%s: the empty file is not one file", alg)
		}
		emptyFolder := must[*FolderList](t)(DecodeFolderList(alg, nil))
		if emptyFolder.Hash() != FolderHash(0, 0, ZeroHash(alg)) || emptyFolder.Hash() == emptyFile.Hash() {
			t.Fatalf("%s: the empty folder is the empty file", alg)
		}
	}
	// The chunks' order, their number and their lengths are all covered.
	otherOrder := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(2, 7), chunkOf(1, 5), chunkOf(1, 5)}))
	oneLess := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 5), chunkOf(2, 7)}))
	otherLength := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 5), chunkOf(2, 6), chunkOf(1, 6)}))
	if otherLength.Size() != list.Size() {
		t.Fatal(otherLength.Size())
	}
	for _, other := range []*FileList{otherOrder, oneLess, otherLength} {
		if other.Hash() == list.Hash() {
			t.Fatal("a file's hash does not cover its chunks' order, number and lengths")
		}
	}
	// A list keeps its own copy of what it was made from.
	items := []ChunkRef{chunkOf(1, 5), chunkOf(2, 7)}
	kept := must[*FileList](t)(NewFileList(HashAlgSHA256, items))
	items[0] = chunkOf(9, 9)
	if kept.Hash() != oneLess.Hash() || !bytes.Equal(kept.Encode(), oneLess.Encode()) {
		t.Fatal("a list changed with the slice it was made from")
	}
}

func TestAnEntryDiffersWithItsNameKindSizeHashAndExtraData(t *testing.T) {
	target := smallFile(t, 1)
	of := func(entry Entry) Hash {
		return must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{entry})).Hash()
	}
	base := of(plainEntry(t, "a", target))
	others := map[string]Hash{
		"another name":    of(plainEntry(t, "b", target)),
		"a folder":        of(plainEntry(t, "a", Target{Kind: KindFolder, Hash: target.Hash, Size: target.Size})),
		"another size":    of(plainEntry(t, "a", Target{Kind: KindFile, Hash: target.Hash, Size: target.Size + 1})),
		"another file":    of(plainEntry(t, "a", smallFile(t, 2))),
		"with extra data": of(must[Entry](t)(NewEntry("a", target, must[ExtraData](t)(ExtraData{}.WithText("mode", "755"))))),
	}
	seen := map[Hash]string{base: "the entry itself"}
	for what, hash := range others {
		if before, twice := seen[hash]; twice {
			t.Fatalf("%s has the hash of %s", what, before)
		}
		seen[hash] = what
	}
	// An entry that is neither a file nor a folder is no entry.
	for _, kind := range []Kind{0, 3, 0xff} {
		if _, err := NewEntry("a", Target{Kind: kind, Hash: target.Hash, Size: target.Size}, ExtraData{}); err == nil {
			t.Fatalf("an entry of kind %d was made", kind)
		}
	}
	// An entry whose target has no valid hash algorithm is refused.
	if _, err := NewEntry("a", Target{Kind: KindFile, Size: 1}, ExtraData{}); err == nil {
		t.Fatal("an entry with zero hash algorithm was made")
	}
	// The zero value is not an entry, and no folder holds it.
	if _, err := NewFolderList(HashAlgSHA256, []Entry{{}}); err == nil {
		t.Fatal("a folder was made of an entry that was never made")
	}
	// Cross-algorithm entries and items are refused.
	if _, err := NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "a", smallFileAlg(t, HashAlgSHA3_512, 1))}); err == nil {
		t.Fatal("a SHA-256 folder accepted a SHA3-512 entry")
	}
	if _, err := NewFileList(HashAlgSHA256, []ChunkRef{chunkOfAlg(HashAlgSHA3_512, 1, 5)}); err == nil {
		t.Fatal("a SHA-256 file accepted a SHA3-512 chunk")
	}
	if _, err := NewFileList(HashAlg(0x1e), nil); err == nil {
		t.Fatal("NewFileList accepted unsupported algorithm")
	}
	if _, err := NewFolderList(HashAlg(0x13), nil); err == nil {
		t.Fatal("NewFolderList accepted unsupported algorithm")
	}
}

func TestNamesAreHeldToTheRules(t *testing.T) {
	for _, name := range []string{"a", "A", ".a", "...", "a b", `a\b`, "été", strings.Repeat("x", 255)} {
		takes(t, fmt.Sprintf("the name %q", name), CheckName(name))
	}
	for _, name := range []string{"", ".", "..", "a/b", "/", "a\x00b", strings.Repeat("x", 256), "\xff\xfe", "a\xc3"} {
		err := CheckName(name)
		if !errors.Is(err, ErrInvalidName) {
			t.Fatalf("the name %q: %v", name, err)
		}
		if _, err := NewEntry(name, smallFile(t, 1), ExtraData{}); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("an entry was made under the name %q: %v", name, err)
		}
	}
	// The name an error tells is cut to 80 characters.
	var told *Error
	if err := CheckName(strings.Repeat("x", 300)); !errors.As(err, &told) || len(told.Name) != 80 {
		t.Fatalf("a long name is told in %d bytes", len(told.Name))
	}
	// Names are compared as bytes: these are two names.
	if _, err := NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "File", smallFile(t, 1)), plainEntry(t, "file", smallFile(t, 2))}); err != nil {
		t.Fatal(err)
	}
}

func TestAFolderListIsSortedByItsNamesBytesWithNoNameTwice(t *testing.T) {
	if _, err := NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "b", smallFile(t, 1)), plainEntry(t, "a", smallFile(t, 2))}); err == nil {
		t.Fatal("a folder was made of entries out of order")
	}
	if _, err := NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "a", smallFile(t, 1)), plainEntry(t, "a", smallFile(t, 1))}); err == nil {
		t.Fatal("a folder was made with a name twice")
	}
	// Bytes, not letters: "Z" sorts before "a", and "a" before "a0".
	list := folderNamed(t, "Z", "a", "a0", "b")
	if entry, found := list.Get("a0"); !found || entry.Name() != "a0" {
		t.Fatal("a name that is there was not found")
	}
	for _, name := range []string{"a1", "", "A", "c", "a0 "} {
		if _, found := list.Get(name); found {
			t.Fatalf("%q was found", name)
		}
	}
	if _, err := DecodeFolderList(HashAlgSHA256, joined(list.Encode(), folderNamed(t, "B").Encode())); err == nil {
		t.Fatal("a list out of order was read")
	}
	if _, err := DecodeFolderList(HashAlgSHA256, joined(folderNamed(t, "a").Encode(), folderNamed(t, "a").Encode())); err == nil {
		t.Fatal("a list with a name twice was read")
	}
	// What is read is what was written.
	read := must[*FolderList](t)(DecodeFolderList(HashAlgSHA256, list.Encode()))
	if read.Hash() != list.Hash() || read.Size() != list.Size() || read.Count() != 4 || read.EncodedLen() != list.EncodedLen() || !bytes.Equal(read.Encode(), list.Encode()) {
		t.Fatal("a folder's list does not read back")
	}
}

func TestExtraDataIsHeldToItsLimitsAndReadInOneWayOnly(t *testing.T) {
	var extra ExtraData
	_, err := extra.WithText("", "x")
	refuses(t, "a value with no name", err)
	_, err = extra.WithText(strings.Repeat("n", 65), "x")
	refuses(t, "a name of 65 bytes", err)
	_, err = extra.WithText("\xff", "x")
	refuses(t, "a name that is not UTF-8", err)
	extra = must[ExtraData](t)(extra.With(strings.Repeat("n", 64), make([]byte, 1024)))
	_, err = extra.With("big", make([]byte, 1025))
	refuses(t, "a value of 1,025 bytes", err)
	for index := range 31 {
		extra = must[ExtraData](t)(extra.WithText(fmt.Sprintf("k%02d", index), "v"))
	}
	if extra.Len() != 32 {
		t.Fatal(extra.Len())
	}
	_, err = extra.WithText("one-more", "v")
	refuses(t, "a 33rd value", err)
	// A name that is there is set again, and the set it was taken from is
	// as it was.
	again := must[ExtraData](t)(extra.WithText("k00", "again"))
	if text, _ := again.Text("k00"); text != "again" || again.Len() != 32 {
		t.Fatalf("the value that was set again is %q", text)
	}
	if text, _ := extra.Text("k00"); text != "v" {
		t.Fatalf("a set was changed after it was made: %q", text)
	}
	if without := again.Without("k00"); without.Len() != 31 || again.Len() != 32 {
		t.Fatal("taking a value away changed the set it was taken from")
	}
	if _, found := again.Without("k00").Get("k00"); found {
		t.Fatal("a value that was taken away is still there")
	}
	extra = again
	// A value is bytes: it is text only when it is UTF-8. What is given out
	// is a copy.
	raw := must[ExtraData](t)(ExtraData{}.With("raw", []byte{0xff, 0x00}))
	if _, isText := raw.Text("raw"); isText {
		t.Fatal("bytes that are not UTF-8 were given as text")
	}
	value, _ := raw.Get("raw")
	value[0] = 0
	if value, found := raw.Get("raw"); !found || !bytes.Equal(value, []byte{0xff, 0x00}) {
		t.Fatal("a value was changed through the copy that was given out")
	}
	var names []string
	for name := range extra.All() {
		names = append(names, name)
	}
	if len(names) != 32 || !slices.IsSorted(names) {
		t.Fatal("the values are not given in the order of their names")
	}
	read := func(content []byte) (ExtraData, error) {
		r := reader{bytes: content, what: "extra data"}
		extra, err := decodeExtraData(&r)
		if err != nil {
			return ExtraData{}, err
		}
		return extra, r.finish()
	}
	written := extra.appendTo(nil)
	if len(written) != extra.encodedLen() || len(written) > MaxExtraBytes {
		t.Fatal(len(written))
	}
	if back := must[ExtraData](t)(read(written)); !back.Equal(extra) || !extra.Equal(back) {
		t.Fatal("extra data does not read back")
	}
	if none := must[ExtraData](t)(read([]byte{0, 0})); none.Len() != 0 || !none.Equal(ExtraData{}) {
		t.Fatal("no values were read as some")
	}
	if two := must[ExtraData](t)(read([]byte{0, 2, 0, 1, 'a', 0, 1, 1, 0, 1, 'b', 0, 0})); two.Len() != 2 {
		t.Fatal(two.Len())
	}
	for what, bad := range map[string][]byte{
		"values out of order":      {0, 2, 0, 1, 'b', 0, 0, 0, 1, 'a', 0, 0},
		"a name twice":             {0, 2, 0, 1, 'a', 0, 0, 0, 1, 'a', 0, 0},
		"an empty name":            {0, 1, 0, 0, 0, 0},
		"a name that is not UTF-8": {0, 1, 0, 1, 0xff, 0, 0},
		"a value cut short":        {0, 1, 0, 1, 'a', 0, 5, 1},
		"fewer values than said":   {0, 2, 0, 1, 'a', 0, 0},
		"a byte after the end":     {0, 0, 0},
		"33 values":                {0, 33},
		"nothing":                  {},
		"half a count":             {0},
		"a name of 65 bytes":       joined([]byte{0, 1, 0, 65}, bytes.Repeat([]byte{'n'}, 65), []byte{0, 0}),
		"a value of 1,025 bytes":   joined([]byte{0, 1, 0, 1, 'a', 0x04, 0x01}, make([]byte, 1025)),
	} {
		_, err := read(bad)
		refuses(t, what, err)
	}
}

func TestListsAreReadStrictly(t *testing.T) {
	for _, alg := range bothAlgs {
		hash := HashOf(alg, []byte("x"))
		// A file's list: whole items, and chunks of 1 byte to 8 MiB.
		item := func(length uint32) []byte { return joined(hash.Bytes(), be32(length)) }
		for what, content := range map[string][]byte{
			"a chunk of 1 byte": item(1),
			"a chunk of 8 MiB":  item(MaxChunkBytes),
			"two chunks":        joined(item(1), item(2)),
		} {
			_, err := DecodeFileList(alg, content)
			takes(t, fmt.Sprintf("%s %s", alg, what), err)
			_, err = DecodeOpenFile(alg, content)
			takes(t, fmt.Sprintf("%s %s", alg, what), err)
		}
		for what, content := range map[string][]byte{
			"a chunk of no bytes":          item(0),
			"a chunk of more than 8 MiB":   item(MaxChunkBytes + 1),
			"an item cut short":            item(1)[:alg.ListItemBytes()-1],
			"a byte after the last item":   joined(item(1), []byte{0}),
			"a chunk of the widest length": item(math.MaxUint32),
		} {
			_, err := DecodeFileList(alg, content)
			refuses(t, fmt.Sprintf("%s %s", alg, what), err)
			_, err = DecodeOpenFile(alg, content)
			refuses(t, fmt.Sprintf("%s %s", alg, what), err)
		}
		if _, err := ChunkRefOf(alg, nil); err == nil {
			t.Fatalf("%s: a chunk of no bytes was made", alg)
		}
		if _, err := ChunkRefOf(alg, make([]byte, MaxChunkBytes+1)); err == nil {
			t.Fatalf("%s: a chunk of more than 8 MiB was made", alg)
		}
		if whole, err := ChunkRefOf(alg, make([]byte, MaxChunkBytes)); err != nil || whole.Length != MaxChunkBytes {
			t.Fatalf("%s: a chunk of 8 MiB was not made", alg)
		}
		if made := must[ChunkRef](t)(ChunkRefOf(alg, []byte("x"))); made != (ChunkRef{Hash: hash, Length: 1}) || !made.Matches([]byte("x")) || made.Matches([]byte("y")) || made.Matches([]byte("xx")) {
			t.Fatalf("%s: a chunk's item is not its hash and its length", alg)
		}
		if _, err := NewFileList(alg, []ChunkRef{{Hash: hash, Length: 0}}); err == nil {
			t.Fatalf("%s: a file was made with a chunk of no bytes", alg)
		}
		// A folder's list: every entry whole, of a known kind, validly named.
		for _, kind := range []byte{1, 2} {
			_, err := DecodeFolderList(alg, entryBytes(kind, 3, hash, "a", noExtra))
			takes(t, fmt.Sprintf("%s an entry of kind %d", alg, kind), err)
		}
		for _, kind := range []byte{0, 3, 0x10, 0xff} {
			_, err := DecodeFolderList(alg, entryBytes(kind, 3, hash, "a", noExtra))
			refuses(t, fmt.Sprintf("%s an entry of kind %d", alg, kind), err)
		}
		for _, name := range []string{"", ".", "..", "a/b", "a\x00", "\xff\xfe", strings.Repeat("x", 256)} {
			_, err := DecodeFolderList(alg, entryBytes(1, 3, hash, name, noExtra))
			refuses(t, fmt.Sprintf("%s an entry named %q", alg, name), err)
			_, err = DecodeOpenFolder(alg, entryBytes(1, 3, hash, name, noExtra))
			refuses(t, fmt.Sprintf("%s an entry named %q, in a list that is kept open", alg, name), err)
		}
		whole := entryBytes(1, 3, hash, "a", noExtra)
		for cut := 1; cut < len(whole); cut++ {
			_, err := DecodeFolderList(alg, whole[:cut])
			refuses(t, fmt.Sprintf("%s an entry cut at %d", alg, cut), err)
		}
		_, err := DecodeFolderList(alg, joined(whole, []byte{0}))
		refuses(t, fmt.Sprintf("%s a byte after the last entry", alg), err)
		// A list's sizes are added up, and a sum that does not fit is refused.
		huge := joined(entryBytes(1, math.MaxUint64, hash, "a", noExtra), entryBytes(1, 1, hash, "b", noExtra))
		if _, err := DecodeFolderList(alg, huge); !errors.Is(err, ErrSizeOverflow) {
			t.Fatalf("%s sizes that do not fit: %v", alg, err)
		}
		if _, err := DecodeOpenFolder(alg, huge); !errors.Is(err, ErrSizeOverflow) {
			t.Fatalf("%s sizes that do not fit, in a list that is kept open: %v", alg, err)
		}
	}
	if _, err := ChunkRefOf(HashAlg(0x13), []byte("x")); err == nil {
		t.Fatal("ChunkRefOf accepted unsupported algorithm")
	}
}

func TestARecordIsReadStrictly(t *testing.T) {
	for _, alg := range bothAlgs {
		top := folderNamedAlg(t, alg, "a", "b").Target()
		itemBytes := uint64(alg.ListItemBytes())
		totals := Totals{Chunks: 2, ChunkBytes: 3, ListBytes: 300}
		extra := must[ExtraData](t)(ExtraData{}.WithText(ChunkingKey, "a caller cannot set this"))
		extra = must[ExtraData](t)(extra.WithText(TimestampKey, "2026-11-12T00:00:00Z"))
		record := must[*Record](t)(NewRecord(top, totals, FastCDCV1, extra))
		if tag, _ := record.Extra().Text(ChunkingKey); tag != "fastcdc-v1" || record.Chunking() != FastCDCV1 || record.Top() != top || record.Totals() != totals || record.Alg() != alg {
			t.Fatalf("%s: the record says %q", alg, tag)
		}
		encoded := record.Encode()
		read := must[*Record](t)(DecodeRecord(encoded))
		if !bytes.Equal(read.Encode(), encoded) || read.Top() != top || read.Totals() != totals || read.Chunking() != FastCDCV1 || !read.Extra().Equal(record.Extra()) || read.Alg() != alg {
			t.Fatalf("%s: a record does not read back", alg)
		}
		if record.Root() != RootOfRecord(alg, encoded) || len(encoded) > alg.MaxRecordBytes() || len(encoded) > MaxRecordBytes {
			t.Fatalf("%s: a record's root is not the hash of its bytes", alg)
		}
		for cut := range len(encoded) {
			_, err := DecodeRecord(encoded[:cut])
			refuses(t, fmt.Sprintf("%s a record cut at %d", alg, cut), err)
		}
		_, err := DecodeRecord(joined(encoded, []byte{0}))
		refuses(t, fmt.Sprintf("%s a byte after a record", alg), err)
		changed := func(at int, value byte) []byte {
			out := slices.Clone(encoded)
			out[at] = value
			return out
		}
		_, err = DecodeRecord(changed(0, 0x21))
		refuses(t, fmt.Sprintf("%s a record under another mark", alg), err)
		for _, badAlg := range []byte{0x00, 0x11, 0x13, 0x16, 0x1e, 0xff} {
			_, err = DecodeRecord(changed(1, badAlg))
			refuses(t, fmt.Sprintf("%s a record with alg %#x", alg, badAlg), err)
		}
		for _, kind := range []byte{0, 3, 0xff} {
			_, err = DecodeRecord(changed(2, kind))
			refuses(t, fmt.Sprintf("%s a record of kind %d", alg, kind), err)
		}
		fixedLen := alg.RecordFixedBytes()
		// A record that does not say how its tree was chunked is no record.
		_, err = DecodeRecord(joined(encoded[:fixedLen], noExtra))
		refuses(t, fmt.Sprintf("%s a record that does not say how its tree was chunked", alg), err)
		_, err = DecodeRecord(joined(encoded[:fixedLen], []byte{0, 1, 0, 8}, []byte("chunking"), []byte{0, 8}, []byte("fixed-2m")))
		refuses(t, fmt.Sprintf("%s a record that names a way of chunking nobody knows", alg), err)
		_, err = DecodeRecord(joined(encoded[:fixedLen], []byte{0, 1, 0, 8}, []byte("chunking"), []byte{0, 2}, []byte{0xff, 0xfe}))
		refuses(t, fmt.Sprintf("%s a record whose way of chunking is not text", alg), err)
		// Totals that no tree can have, made and read.
		for what, bad := range map[string]Totals{
			"more chunks than chunk bytes":                {3, 2, 300},
			"more chunk bytes than the tree holds":        {1, top.Size + 1, 300},
			"lists too short to name the chunks":          {2, 3, 2*itemBytes - 1},
			"bytes without chunks":                        {0, 1, 0},
			"more chunks than any list of lists can name": {math.MaxUint64, math.MaxUint64, math.MaxUint64},
		} {
			_, err := NewRecord(top, bad, FastCDCV1, ExtraData{})
			refuses(t, fmt.Sprintf("%s %s", alg, what), err)
			written := oracleRecordBytes(2, top.Size, top.Hash, [3]uint64{bad.Chunks, bad.ChunkBytes, bad.ListBytes}, oracleChunkingTag("fastcdc-v1"))
			_, err = DecodeRecord(written)
			refuses(t, fmt.Sprintf("%s %s, in a record that is read", alg, what), err)
		}
		// The same record with totals that a tree can have is read.
		good := oracleRecordBytes(2, top.Size, top.Hash, [3]uint64{2, 3, 300}, oracleChunkingTag("fastcdc-v1"))
		takes(t, fmt.Sprintf("%s a record written by hand", alg), func() error { _, err := DecodeRecord(good); return err }())
		// A file on top has no folders' lists: its lists are whole items.
		fileTop := must[*FileList](t)(NewFileList(alg, []ChunkRef{chunkOfAlg(alg, 1, 5)})).Target()
		_, err = NewRecord(fileTop, Totals{Chunks: 1, ChunkBytes: 5, ListBytes: itemBytes + 1}, FastCDCV1, ExtraData{})
		refuses(t, fmt.Sprintf("%s a file's lists that are not whole items", alg), err)
		_, err = NewRecord(fileTop, Totals{Chunks: 1, ChunkBytes: 5, ListBytes: itemBytes}, FastCDCV1, ExtraData{})
		takes(t, fmt.Sprintf("%s a file of one chunk", alg), err)
		// One chunk holds 8 MiB at most.
		bigTop := Target{Kind: KindFile, Hash: fileTop.Hash, Size: MaxChunkBytes + 1}
		_, err = NewRecord(bigTop, Totals{Chunks: 1, ChunkBytes: MaxChunkBytes + 1, ListBytes: itemBytes}, FastCDCV1, ExtraData{})
		refuses(t, fmt.Sprintf("%s one chunk of more than 8 MiB", alg), err)
		_, err = NewRecord(bigTop, Totals{Chunks: 2, ChunkBytes: MaxChunkBytes + 1, ListBytes: 2 * itemBytes}, FastCDCV1, ExtraData{})
		takes(t, fmt.Sprintf("%s two chunks of more than 8 MiB together", alg), err)
		// A record is neither a file's nor a folder's when its top is neither.
		_, err = NewRecord(Target{Kind: 3, Hash: top.Hash, Size: top.Size}, totals, FastCDCV1, ExtraData{})
		refuses(t, fmt.Sprintf("%s a record of a top that is neither a file nor a folder", alg), err)
	}
	// A record whose top has no valid algorithm is refused.
	_, err := NewRecord(Target{Kind: KindFile, Size: 0}, Totals{}, FastCDCV1, ExtraData{})
	refuses(t, "a record with zero hash algorithm", err)
	// B-03: NewRecord refuses an invalid fixed chunk size.
	_, err = NewRecord(smallFile(t, 1), Totals{Chunks: 1, ChunkBytes: 2, ListBytes: 36}, Chunking{fixed: MaxChunkBytes + 1}, ExtraData{})
	refuses(t, "a record with invalid fixed chunk size", err)
}

func TestAWayOfChunkingHasOneSpellingAndHoldsChunksToItsLengths(t *testing.T) {
	fixed := func(size uint32) Chunking { return must[Chunking](t)(FixedChunking(size)) }
	if FastCDCV1.Tag() != "fastcdc-v1" || FastCDC256kV1.Tag() != "fastcdc-256k-v1" || fixed(16).Tag() != "fixed-16" ||
		(Chunking{}) != FastCDCV1 || FastCDCV1Chunking() != FastCDCV1 || FastCDC256kV1Chunking() != FastCDC256kV1 {
		t.Fatal("a way of chunking is spelled another way")
	}
	if !FastCDCV1.IsContentDefined() || !FastCDC256kV1.IsContentDefined() || fixed(16).IsContentDefined() {
		t.Fatal("IsContentDefined is wrong")
	}
	if FastCDCV1.MaxChunkBytes() != FastCDCMaxSize || FastCDC256kV1.MaxChunkBytes() != FastCDC256kMaxSize || fixed(16).MaxChunkBytes() != 16 {
		t.Fatal("MaxChunkBytes is wrong")
	}
	for _, chunking := range []Chunking{FastCDCV1, FastCDC256kV1, fixed(1), fixed(16), fixed(MaxChunkBytes)} {
		if read, err := ChunkingFromTag([]byte(chunking.Tag())); err != nil || read != chunking {
			t.Fatalf("%s does not read back: %v", chunking.Tag(), err)
		}
	}
	for _, tag := range []string{
		"", "no-such-chunker", "unknown-profile-v99", "FASTCDC-V1", "FASTCDC-256K-V1", "fastcdc-v1 ", " fastcdc-v1",
		"fastcdc-256k-v1 ", " fastcdc-256k-v1", "fixed-", "fixed-0", "fixed-016", "fixed-+16", "fixed--16",
		"fixed-16 ", "fixed-2m", "fixed-1e3", "fixed-8388609", "fixed-99999999", "fixed-4294967297", "fixed-18446744073709551617", "Fixed-16",
	} {
		if _, err := ChunkingFromTag([]byte(tag)); err == nil {
			t.Fatalf("the tag %q was read", tag)
		}
	}
	if _, err := FixedChunking(0); err == nil {
		t.Fatal("chunks of no bytes")
	}
	if _, err := FixedChunking(MaxChunkBytes + 1); err == nil {
		t.Fatal("chunks of more than 8 MiB")
	}
	if size, isFixed := fixed(16).Fixed(); size != 16 || !isFixed {
		t.Fatal(size, isFixed)
	}
	if _, isFixed := FastCDCV1.Fixed(); isFixed {
		t.Fatal("chunking by content has a fixed size")
	}
	if _, isFixed := FastCDC256kV1.Fixed(); isFixed {
		t.Fatal("fastcdc-256k-v1 has a fixed size")
	}
	const least, most = FastCDCMinSize, FastCDCMaxSize
	const least256k, most256k = FastCDC256kMinSize, FastCDC256kMaxSize
	for _, check := range []struct {
		chunking Chunking
		length   uint32
		isLast   bool
		fits     bool
	}{
		{FastCDCV1, least + 1, false, true},
		{FastCDCV1, most, false, true},
		// The chunker never stops there.
		{FastCDCV1, least, false, false},
		{FastCDCV1, 1, false, false},
		{FastCDCV1, most + 1, false, false},
		{FastCDCV1, 0, false, false},
		{FastCDCV1, 1, true, true},
		{FastCDCV1, least, true, true},
		{FastCDCV1, most, true, true},
		{FastCDCV1, most + 1, true, false},
		{FastCDCV1, 0, true, false},
		{FastCDC256kV1, least256k + 1, false, true},
		{FastCDC256kV1, most256k, false, true},
		{FastCDC256kV1, least256k, false, false},
		{FastCDC256kV1, 1, false, false},
		{FastCDC256kV1, most256k + 1, false, false},
		{FastCDC256kV1, 0, false, false},
		{FastCDC256kV1, 1, true, true},
		{FastCDC256kV1, least256k, true, true},
		{FastCDC256kV1, most256k, true, true},
		{FastCDC256kV1, most256k + 1, true, false},
		{FastCDC256kV1, 0, true, false},
		{fixed(16), 16, false, true},
		{fixed(16), 15, false, false},
		{fixed(16), 17, false, false},
		{fixed(16), 0, false, false},
		{fixed(16), 1, true, true},
		{fixed(16), 16, true, true},
		{fixed(16), 17, true, false},
		{fixed(16), 0, true, false},
	} {
		if err := check.chunking.CheckLength(check.length, check.isLast); (err == nil) != check.fits {
			t.Fatalf("%s, a chunk of %d, the last: %v: %v", check.chunking.Tag(), check.length, check.isLast, err)
		}
	}
}

func TestAFilesSizeBoundsHowManyChunksItCanHave(t *testing.T) {
	const step, most = uint64(FastCDCMinSize) + 1, uint64(FastCDCMaxSize)
	content := FastCDCV1
	for _, bound := range []struct{ size, fewest, most uint64 }{
		{0, 0, 0},
		{1, 1, 1},
		{step, 1, 1},
		{step + 1, 1, 2},
		{most, 1, 16},
		{most + 1, 2, 16},
		{2*step + 1, 1, 3},
		// A terabyte: at most about two million chunks, never a billion.
		// The most is 2,097,148 chunks of 524,289 bytes, and a last one
		// of 4.
		{1 << 40, 131_072, 2_097_149},
	} {
		if fewest, most := content.CountBounds(bound.size); fewest != bound.fewest || most != bound.most {
			t.Fatalf("a file of %d bytes has %d to %d chunks", bound.size, fewest, most)
		}
	}
	if 2_097_148*step+4 != 1<<40 {
		t.Fatal("the sum is wrong")
	}
	takes(t, "a terabyte in 500,000 chunks", content.CheckCount(1<<40, 500_000))
	takes(t, "a terabyte in the most chunks", content.CheckCount(1<<40, 2_097_149))
	takes(t, "a terabyte in the fewest chunks", content.CheckCount(1<<40, 131_072))
	refuses(t, "a terabyte in one chunk more than the most", content.CheckCount(1<<40, 2_097_150))
	refuses(t, "a terabyte in one chunk fewer than the fewest", content.CheckCount(1<<40, 131_071))
	refuses(t, "an empty file of one chunk", content.CheckCount(0, 1))
	refuses(t, "a file of one byte in no chunks", content.CheckCount(1, 0))
	// The widest size there is does not wrap.
	if fewest, most := content.CountBounds(math.MaxUint64); fewest != (math.MaxUint64-1)/most0()+1 || most <= fewest {
		t.Fatalf("the widest size has %d to %d chunks", fewest, most)
	}
	// What the bounds say is what lists of fitting chunks can add up to.
	fixed := must[Chunking](t)(FixedChunking(4))
	for size := range uint64(40) {
		chunks := uint64(len(fixed.Cut(make([]byte, size))))
		if fewest, most := fixed.CountBounds(size); fewest != chunks || most != chunks {
			t.Fatalf("%d bytes in chunks of 4 are %d chunks, and the bounds say %d to %d", size, chunks, fewest, most)
		}
	}
	list := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 4), chunkOf(2, 4), chunkOf(3, 3)}))
	takes(t, "chunks of 4, 4 and 3 as cut at 4", list.CheckChunking(fixed))
	refuses(t, "chunks of 4, 4 and 3 as cut at 5", list.CheckChunking(must[Chunking](t)(FixedChunking(5))))
	refuses(t, "chunks of 4, 4 and 3 as cut by content", list.CheckChunking(content))
	shortInTheMiddle := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 4), chunkOf(2, 3), chunkOf(3, 4)}))
	refuses(t, "a short chunk in the middle", shortInTheMiddle.CheckChunking(fixed))
	shortAtTheStart := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 3), chunkOf(2, 4)}))
	refuses(t, "a short chunk at the start", shortAtTheStart.CheckChunking(fixed))
	takes(t, "the empty file", must[*FileList](t)(NewFileList(HashAlgSHA256, nil)).CheckChunking(content))
	takes(t, "the empty file, cut at 4", must[*FileList](t)(NewFileList(HashAlgSHA256, nil)).CheckChunking(fixed))
}

// most0 is the most bytes a chunk holds when a file is chunked by content.
func most0() uint64 { return FastCDCMaxSize }

func TestEveryBranchOfAFileChecksAndGivesTheByteItStartsAt(t *testing.T) {
	for _, alg := range bothAlgs {
		for count := 1; count <= 17; count++ {
			items := make([]ChunkRef, count)
			for index := range items {
				items[index] = chunkOfAlg(alg, byte(index), uint32(index%5)+1)
			}
			list := must[*FileList](t)(NewFileList(alg, items))
			open := must[*OpenFile](t)(NewOpenFile(list))
			read := must[*OpenFile](t)(DecodeOpenFile(alg, list.Encode()))
			if read.List().Hash() != list.Hash() || open.List() != list {
				t.Fatalf("%s: a list that is kept open is another list", alg)
			}
			target := list.Target()
			var before uint64
			for start := range uint64(count) {
				for end := start + 1; end <= uint64(count); end++ {
					what := fmt.Sprintf("%s %d chunks, %d up to %d", alg, count, start, end)
					branch := must[*FileBranch](t)(open.Open(start, end))
					encoded := branch.Encode()
					if !bytes.Equal(encoded, must[*FileBranch](t)(list.Open(start, end)).Encode()) || !bytes.Equal(encoded, must[*FileBranch](t)(read.Open(start, end)).Encode()) {
						t.Fatalf("%s: a list that is kept open shows another branch", what)
					}
					back := must[*FileBranch](t)(DecodeFileBranch(encoded))
					if !bytes.Equal(back.Encode(), encoded) || back.Count() != uint64(count) || back.Start() != start || back.Alg() != alg {
						t.Fatalf("%s: the branch does not read back", what)
					}
					if at, err := back.Check(target); err != nil || at != before {
						t.Fatalf("%s: the branch starts at byte %d, and not %d (%v)", what, at, before, err)
					}
					if !slices.Equal(branch.Items(), items[start:end]) {
						t.Fatalf("%s: the branch shows other chunks", what)
					}
				}
				if at, found := open.StartOf(start); !found || at != before {
					t.Fatalf("%s: chunk %d of %d starts at %d", alg, start, count, at)
				}
				before += uint64(items[start].Length)
			}
			if at, found := open.StartOf(uint64(count)); !found || at != list.Size() || before != list.Size() {
				t.Fatalf("%s: the end of %d chunks is at %d", alg, count, at)
			}
			if _, found := open.StartOf(uint64(count) + 1); found {
				t.Fatalf("%s: a chunk after the end has a start", alg)
			}
		}
	}
}

func TestABranchOfAFileIsRefusedForAnyOtherFileCountOrPlace(t *testing.T) {
	for _, alg := range bothAlgs {
		items := make([]ChunkRef, 9)
		for index := range items {
			items[index] = chunkOfAlg(alg, byte(index), 4)
		}
		list := must[*FileList](t)(NewFileList(alg, items))
		target := list.Target()
		branch := must[*FileBranch](t)(list.Open(3, 5))
		if at, err := branch.Check(target); err != nil || at != 12 {
			t.Fatal(at, err)
		}
		// Another file, another size, a folder, and another hash algorithm.
		if _, err := branch.Check(smallFileAlg(t, alg, 1)); !errors.Is(err, ErrSizeMismatch) {
			t.Fatalf("%s another file: %v", alg, err)
		}
		if _, err := branch.Check(Target{Kind: KindFile, Hash: HashOf(alg, []byte("other")), Size: target.Size}); !errors.Is(err, ErrHashMismatch) {
			t.Fatalf("%s another hash: %v", alg, err)
		}
		if _, err := branch.Check(Target{Kind: KindFile, Hash: target.Hash, Size: target.Size + 1}); !errors.Is(err, ErrSizeMismatch) {
			t.Fatalf("%s another size: %v", alg, err)
		}
		if _, err := branch.Check(Target{Kind: KindFolder, Hash: target.Hash, Size: target.Size}); err == nil {
			t.Fatalf("%s a branch of a file was taken for a folder", alg)
		}
		otherAlg := HashAlgSHA3_512
		if alg == HashAlgSHA3_512 {
			otherAlg = HashAlgSHA256
		}
		if _, err := branch.Check(Target{Kind: KindFile, Hash: ZeroHash(otherAlg), Size: target.Size}); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s branch checked against %s target: %v", alg, otherAlg, err)
		}
		// The same bytes with another count, another place, or one item less.
		encoded := branch.Encode()
		with := func(at int, value byte) error {
			changed := slices.Clone(encoded)
			changed[at] = value
			branch, err := DecodeFileBranch(changed)
			if err != nil {
				return err
			}
			_, err = branch.Check(target)
			return err
		}
		last := len(encoded) - 1
		refuses(t, fmt.Sprintf("%s unknown alg", alg), with(0, 0x13))
		refuses(t, fmt.Sprintf("%s the branch as of a file of 10 chunks", alg), with(8, 10))
		refuses(t, fmt.Sprintf("%s the branch as of a file of 8 chunks", alg), with(8, 8))
		refuses(t, fmt.Sprintf("%s the branch one place on", alg), with(16, 4))
		refuses(t, fmt.Sprintf("%s the branch one place back", alg), with(16, 2))
		refuses(t, fmt.Sprintf("%s the branch with one item less", alg), with(20, 1))
		refuses(t, fmt.Sprintf("%s the branch with no items", alg), with(20, 0))
		refuses(t, fmt.Sprintf("%s the branch with another chunk", alg), with(21, encoded[21]^1))
		lenPos := 21 + alg.ListItemBytes() - 1
		refuses(t, fmt.Sprintf("%s the branch with another length for a chunk", alg), with(lenPos, encoded[lenPos]^1))
		refuses(t, fmt.Sprintf("%s the branch with another size for a carried node", alg), with(last, encoded[last]^1))
		takes(t, fmt.Sprintf("%s the branch as it is", alg), with(8, 9))
		// Every single byte of it counts.
		for at := range encoded {
			refuses(t, fmt.Sprintf("%s the branch with byte %d changed", alg, at), with(at, encoded[at]^0x80))
		}
		for cut := range len(encoded) {
			_, err := DecodeFileBranch(encoded[:cut])
			refuses(t, fmt.Sprintf("%s a branch cut at %d", alg, cut), err)
		}
		_, err := DecodeFileBranch(joined(encoded, []byte{0}))
		refuses(t, fmt.Sprintf("%s a byte after a branch", alg), err)
		// The chunks' lengths are held to the way of chunking, when one is given.
		if _, err := branch.CheckWithChunking(target, must[Chunking](t)(FixedChunking(4))); err != nil {
			t.Fatal(err)
		}
		if _, err := branch.CheckWithChunking(target, must[Chunking](t)(FixedChunking(5))); err == nil {
			t.Fatalf("%s: chunks of 4 were taken as cut at 5", alg)
		}
		if _, err := branch.CheckWithChunking(target, FastCDCV1); err == nil {
			t.Fatalf("%s: chunks of 4 were taken as cut by content", alg)
		}
		// A branch that claims more carried nodes than any list needs.
		crowded := joined(encoded[:21+2*alg.ListItemBytes()], be16(81), make([]byte, 81*(alg.DigestLen()+8)))
		_, err = DecodeFileBranch(crowded)
		refuses(t, fmt.Sprintf("%s a branch that carries 81 nodes", alg), err)
		// A branch that claims more items than it has bytes for.
		hollow := joined(encoded[:17], be32(math.MaxUint32))
		_, err = DecodeFileBranch(hollow)
		refuses(t, fmt.Sprintf("%s a branch that claims more items than it has bytes for", alg), err)
		// And one that claims a list longer than any list.
		endless := joined([]byte{alg.Code()}, be64(MaxListItems+1), be64(3), be32(2), encoded[21:])
		_, err = DecodeFileBranch(endless)
		refuses(t, fmt.Sprintf("%s a branch of a list longer than any list", alg), err)
	}
}

func TestTheChunksThatHoldAStretchOfBytesAreFound(t *testing.T) {
	lengths := []uint32{3, 1, 4, 1, 5, 9, 2, 6}
	items := make([]ChunkRef, len(lengths))
	// Which chunk holds each byte, worked out the long way.
	var holder []uint64
	for index, length := range lengths {
		items[index] = chunkOf(byte(index), length)
		for range length {
			holder = append(holder, uint64(index))
		}
	}
	list := must[*FileList](t)(NewFileList(HashAlgSHA256, items))
	open := must[*OpenFile](t)(NewOpenFile(list))
	size := list.Size()
	if size != 31 {
		t.Fatal(size)
	}
	for offset := range size {
		for length := uint64(1); length <= size-offset; length++ {
			first, after, err := open.ChunksFor(offset, length)
			if err != nil || first != holder[offset] || after != holder[offset+length-1]+1 {
				t.Fatalf("%d bytes from %d are in chunks %d up to %d (%v)", length, offset, first, after, err)
			}
			branch := must[*FileBranch](t)(open.OpenBytes(offset, length))
			startsAt := must[uint64](t)(branch.Check(list.Target()))
			var shown uint64
			for _, item := range branch.Items() {
				shown += uint64(item.Length)
			}
			if startsAt > offset || startsAt+shown < offset+length {
				t.Fatalf("%d bytes from %d: the branch shows %d bytes from %d", length, offset, shown, startsAt)
			}
			// No chunk is shown that holds none of the bytes.
			if first != branch.Start() || after-first != uint64(len(branch.Items())) {
				t.Fatalf("%d bytes from %d: the branch shows more chunks than hold them", length, offset)
			}
		}
	}
	for _, outside := range [][2]uint64{{0, 0}, {size, 1}, {size - 1, 2}, {math.MaxUint64, 2}, {1, math.MaxUint64}, {size, 0}} {
		if _, _, err := open.ChunksFor(outside[0], outside[1]); err == nil {
			t.Fatalf("%d bytes from %d were found", outside[1], outside[0])
		}
		if _, err := open.OpenBytes(outside[0], outside[1]); err == nil {
			t.Fatalf("%d bytes from %d were shown", outside[1], outside[0])
		}
	}
	empty := must[*OpenFile](t)(NewOpenFile(must[*FileList](t)(NewFileList(HashAlgSHA256, nil))))
	if _, _, err := empty.ChunksFor(0, 1); err == nil {
		t.Fatal("a byte of the empty file was found")
	}
	if at, found := empty.StartOf(0); !found || at != 0 {
		t.Fatal("the empty file does not end at byte 0")
	}
}

func TestEveryBranchOfAFolderChecksAndReadsBack(t *testing.T) {
	names := make([]string, 13)
	for index := range names {
		names[index] = fmt.Sprintf("n%02d", index)
	}
	for _, alg := range bothAlgs {
		other := folderNamedAlg(t, alg, "other").Target()
		otherAlg := HashAlgSHA3_512
		if alg == HashAlgSHA3_512 {
			otherAlg = HashAlgSHA256
		}
		for count := 1; count <= len(names); count++ {
			list := folderNamedAlg(t, alg, names[:count]...)
			open := must[*OpenFolder](t)(NewOpenFolder(list))
			read := must[*OpenFolder](t)(DecodeOpenFolder(alg, list.Encode()))
			if read.List().Hash() != list.Hash() || open.List() != list {
				t.Fatalf("%s: a list that is kept open is another list", alg)
			}
			target := list.Target()
			for start := range uint64(count) {
				for end := start + 1; end <= uint64(count); end++ {
					what := fmt.Sprintf("%s %d entries, %d up to %d", alg, count, start, end)
					branch := must[*FolderBranch](t)(open.Open(start, end))
					encoded := branch.Encode()
					if !bytes.Equal(encoded, must[*FolderBranch](t)(list.Open(start, end)).Encode()) || !bytes.Equal(encoded, must[*FolderBranch](t)(read.Open(start, end)).Encode()) {
						t.Fatalf("%s: a list that is kept open shows another branch", what)
					}
					back := must[*FolderBranch](t)(DecodeFolderBranch(encoded))
					if !bytes.Equal(back.Encode(), encoded) || back.Count() != uint64(count) || back.Start() != start || back.Alg() != alg {
						t.Fatalf("%s: the branch does not read back", what)
					}
					takes(t, what, back.Check(target))
					if !slices.EqualFunc(back.Entries(), list.Entries()[start:end], Entry.Equal) {
						t.Fatalf("%s: the branch shows other entries", what)
					}
					refuses(t, what+", for another folder", back.Check(other))
					refuses(t, what+", for a file", back.Check(Target{Kind: KindFile, Hash: target.Hash, Size: target.Size}))
					refuses(t, what+", for a folder of another size", back.Check(Target{Kind: KindFolder, Hash: target.Hash, Size: target.Size + 1}))
					refuses(t, what+", for another hash algorithm", back.Check(Target{Kind: KindFolder, Hash: ZeroHash(otherAlg), Size: target.Size}))
				}
			}
		}
		// A branch is read whole, or not at all.
		list := folderNamedAlg(t, alg, names[:9]...)
		encoded := must[*FolderBranch](t)(list.Open(3, 5)).Encode()
		for cut := range len(encoded) {
			_, err := DecodeFolderBranch(encoded[:cut])
			refuses(t, fmt.Sprintf("%s a branch cut at %d", alg, cut), err)
		}
		_, err := DecodeFolderBranch(joined(encoded, []byte{0}))
		refuses(t, fmt.Sprintf("%s a byte after a branch", alg), err)
		// The carried node that begins the list comes with no name, and every
		// other one with a name: a branch is read in one way only. Here each entry
		// takes (16 + L) bytes (name "n00" is 3 bytes), and a carried node's name
		// follows its (L + 8) bytes.
		entryLen := 16 + alg.DigestLen()
		carriedFixed := alg.DigestLen() + 8
		nameAt := 21 + 2*entryLen + 2 + carriedFixed
		if !bytes.Equal(encoded[nameAt:nameAt+2], []byte{0, 0}) {
			t.Fatalf("%s: the node that begins the list is carried with a name of %d bytes", alg, encoded[nameAt+1])
		}
		_, err = DecodeFolderBranch(joined(encoded[:nameAt], []byte{0, 3}, []byte("n00"), encoded[nameAt+2:]))
		refuses(t, fmt.Sprintf("%s a name for the carried node that begins the list", alg), err)
		fromTheStart := must[*FolderBranch](t)(list.Open(0, 2)).Encode()
		if !bytes.Equal(fromTheStart[nameAt:nameAt+5], joined([]byte{0, 3}, []byte("n02"))) {
			t.Fatalf("%s: the first carried node of a branch from the start is carried as % x", alg, fromTheStart[nameAt:nameAt+5])
		}
		_, err = DecodeFolderBranch(joined(fromTheStart[:nameAt], []byte{0, 0}, fromTheStart[nameAt+5:]))
		refuses(t, fmt.Sprintf("%s no name for a carried node that is not the one that begins the list", alg), err)
	}
}

func TestANameIsShownToBeThereOrNotThereByItsOnePlace(t *testing.T) {
	names := []string{"b", "d", "f", "h", "j", "l", "n"}
	asked := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "b0", "B"}
	for _, alg := range bothAlgs {
		otherAlg := HashAlgSHA3_512
		if alg == HashAlgSHA3_512 {
			otherAlg = HashAlgSHA256
		}
		for count := 1; count <= len(names); count++ {
			list := folderNamedAlg(t, alg, names[:count]...)
			open := must[*OpenFolder](t)(NewOpenFolder(list))
			target := list.Target()
			for _, name := range asked {
				what := fmt.Sprintf("%s %d entries, %q", alg, count, name)
				place, hasPlace := list.PlaceOf(name)
				truth, there := list.Get(name)
				if !hasPlace {
					t.Fatalf("%s has no place", what)
				}
				// The answer the folder gives.
				answer := must[*FolderBranch](t)(list.OpenName(name))
				encoded := answer.Encode()
				if !bytes.Equal(encoded, must[*FolderBranch](t)(open.OpenName(name)).Encode()) {
					t.Fatalf("%s: a list that is kept open gives another answer", what)
				}
				back := must[*FolderBranch](t)(DecodeFolderBranch(encoded))
				if got, found, err := back.CheckName(target, name); err != nil || found != there || (there && !got.Equal(truth)) {
					t.Fatalf("%s: found: %v, and it is there: %v (%v)", what, found, there, err)
				}
				// Any other entry shown in its place is refused, so there is
				// one answer, and it is the true one.
				for other := range uint64(count) {
					shown := must[*FolderBranch](t)(list.Open(other, other+1))
					got, found, err := shown.CheckName(target, name)
					if other != place {
						refuses(t, fmt.Sprintf("%s, answered at %d", what, other), err)
					} else if err != nil || found != there || (there && !got.Equal(truth)) {
						t.Fatalf("%s at its place %d: found: %v, and it is there: %v (%v)", what, other, found, there, err)
					}
				}
				// A branch of two entries is no answer for one name.
				if count >= 2 {
					_, _, err := must[*FolderBranch](t)(list.Open(0, 2)).CheckName(target, name)
					refuses(t, what+", answered by two entries", err)
				}
				// The true answer for another folder is no answer for this one.
				_, _, err := back.CheckName(folderNamedAlg(t, alg, "other").Target(), name)
				refuses(t, what+", answered for another folder", err)
				_, _, err = back.CheckName(Target{Kind: KindFile, Hash: target.Hash, Size: target.Size}, name)
				refuses(t, what+", answered for a file", err)
				_, _, err = back.CheckName(Target{Kind: KindFolder, Hash: ZeroHash(otherAlg), Size: target.Size}, name)
				refuses(t, what+", answered for another hash algorithm", err)
			}
			_, err := list.OpenName("a/b")
			refuses(t, "a name with a slash", err)
			_, _, err = must[*FolderBranch](t)(list.Open(0, 1)).CheckName(target, "")
			refuses(t, "the empty name", err)
		}
	}
}

func TestAnEmptyFolderShowsThatItHoldsNoName(t *testing.T) {
	for _, alg := range bothAlgs {
		empty := must[*FolderList](t)(NewFolderList(alg, nil))
		if _, hasPlace := empty.PlaceOf("a"); hasPlace {
			t.Fatalf("%s: the empty folder has a place for a name", alg)
		}
		answer := must[*FolderBranch](t)(empty.OpenName("a"))
		encoded := answer.Encode()
		if len(encoded) != 23 || encoded[0] != alg.Code() {
			t.Fatalf("%s: the answer of an empty folder takes %d bytes", alg, len(encoded))
		}
		if direct := must[*FolderBranch](t)(EmptyFolderBranch(alg)); !bytes.Equal(direct.Encode(), encoded) || direct.Alg() != alg {
			t.Fatalf("%s: EmptyFolderBranch differs from OpenName on empty folder", alg)
		}
		back := must[*FolderBranch](t)(DecodeFolderBranch(encoded))
		if !bytes.Equal(back.Encode(), encoded) || back.Alg() != alg {
			t.Fatalf("%s: the answer does not read back", alg)
		}
		if _, found, err := back.CheckName(empty.Target(), "a"); err != nil || found {
			t.Fatal(found, err)
		}
		takes(t, fmt.Sprintf("%s the branch of an empty folder", alg), back.Check(empty.Target()))
		// The same answer for a folder that is not empty is refused.
		full := folderNamedAlg(t, alg, "a")
		_, _, err := back.CheckName(full.Target(), "a")
		refuses(t, fmt.Sprintf("%s an empty folder's answer for a folder with entries", alg), err)
		refuses(t, fmt.Sprintf("%s an empty folder's branch for a folder with entries", alg), back.Check(full.Target()))
		// And a branch that shows nothing of a folder with entries is no branch.
		_, err = DecodeFolderBranch(joined([]byte{alg.Code()}, be64(3), make([]byte, 8+4+2)))
		refuses(t, fmt.Sprintf("%s a branch that shows nothing of a folder with entries", alg), err)
		_, err = DecodeFolderBranch(joined([]byte{alg.Code()}, be64(0), make([]byte, 8+4), []byte{0, 1}, make([]byte, alg.DigestLen()+8), []byte{0, 1, 'a'}))
		refuses(t, fmt.Sprintf("%s a branch of an empty folder that carries a node", alg), err)
		// A branch of an empty folder that starts somewhere is no branch either.
		_, err = DecodeFolderBranch(joined([]byte{alg.Code()}, be64(0), be64(1), make([]byte, 4+2)))
		refuses(t, fmt.Sprintf("%s a branch of an empty folder that starts at a place", alg), err)
	}
	if _, err := EmptyFolderBranch(HashAlg(0)); err == nil {
		t.Fatal("EmptyFolderBranch accepted zero algorithm")
	}
	if _, err := EmptyFolderBranch(HashAlg(0x13)); err == nil {
		t.Fatal("EmptyFolderBranch accepted unsupported algorithm")
	}
}

func TestReservedScionicExtraPrefixRefusedByBuildersAndAcceptedByReaders(t *testing.T) {
	// D3: builders refuse scionic.*, readers preserve unknown scionic.* keys.
	if ReservedExtraPrefix != "scionic." {
		t.Fatalf("ReservedExtraPrefix = %q", ReservedExtraPrefix)
	}
	var extra ExtraData
	if _, err := extra.WithText("scionic.future", "1"); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("WithText scionic.future = %v, want ErrInvalidData", err)
	}
	if _, err := extra.With("scionic.", []byte("")); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("With scionic. = %v, want ErrInvalidData", err)
	}
	if ok, err := extra.WithText("scionic", "ok"); err != nil || ok.Len() != 1 {
		t.Fatalf("WithText scionic = %v, %v", ok, err)
	}

	// Decoding bytes carrying an unknown scionic.* key succeeds and preserves it.
	name := []byte("scionic.future")
	raw := joined([]byte{0, 1}, be16(len(name)), name, []byte{0, 1, '1'})
	r := reader{bytes: raw, what: "extra data"}
	decoded, err := decodeExtraData(&r)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.finish(); err != nil {
		t.Fatal(err)
	}
	if got, ok := decoded.Text("scionic.future"); !ok || got != "1" {
		t.Fatalf("decoded scionic.future = %q, %v", got, ok)
	}

	// Passing decoded scionic.* metadata into constructors or builders is refused.
	store := NewMemoryStore()
	builder := NewBuilder(store, FastCDCV1)
	top := must[Target](t)(builder.Folder(nil))
	if _, err := NewEntry("child", top, decoded); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("NewEntry with decoded scionic.* = %v, want ErrInvalidData", err)
	}
	if _, err := NewRecord(top, Totals{}, FastCDCV1, decoded); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("NewRecord with decoded scionic.* = %v, want ErrInvalidData", err)
	}
	if _, err := builder.Finish(top, decoded); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("Builder.Finish with decoded scionic.* = %v, want ErrInvalidData", err)
	}

	// Nor is an entry that was read from a tree with such a key written into a
	// new folder. Reading it loses nothing, and verify/export/import keep it
	// intact.
	carrying := joined([]byte{2}, be64(0), top.Hash.Bytes(), be16(1), []byte("a"), raw)
	list, err := DecodeFolderList(HashAlgSHA256, carrying)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(list.Encode(), carrying) {
		t.Fatal("reading a folder's list lost something")
	}
	if _, err := builder.Folder(list.Entries()); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("Builder.Folder with an entry that carries scionic.* = %v, want ErrInvalidData", err)
	}
	if err := store.Put(StoredFolderList, list.Hash(), carrying); err != nil {
		t.Fatal(err)
	}
	rec := must[*Record](t)(NewRecord(list.Target(), Totals{ListBytes: list.EncodedLen()}, FastCDCV1, ExtraData{}))
	recRoot := rec.Root()
	if err := store.Put(StoredRecord, recRoot.Hash(), rec.Encode()); err != nil {
		t.Fatal(err)
	}
	must[*Summary](t)(Verify(store, recRoot))
	var bundle bytes.Buffer
	if err := Export(store, recRoot, &bundle); err != nil {
		t.Fatal(err)
	}
	imported := NewMemoryStore()
	must[*Summary](t)(Import(imported, recRoot, bytes.NewReader(bundle.Bytes())))
	gotBytes, found, err := imported.Get(StoredFolderList, list.Hash())
	if err != nil || !found || !bytes.Equal(gotBytes, carrying) {
		t.Fatalf("exported/imported folder list with scionic.* changed: found=%v err=%v", found, err)
	}
}

func TestChunkingAndJSONMarshalingRules(t *testing.T) {
	// Chunking TextMarshaler / TextUnmarshaler and JSON roundtrip.
	for _, chunking := range []Chunking{FastCDCV1, FastCDC256kV1, must[Chunking](t)(FixedChunking(16))} {
		raw, err := json.Marshal(chunking)
		if err != nil || string(raw) != `"`+chunking.Tag()+`"` {
			t.Fatalf("json.Marshal(%v) = %s (%v)", chunking, raw, err)
		}
		var back Chunking
		if err := json.Unmarshal(raw, &back); err != nil || back != chunking {
			t.Fatalf("json.Unmarshal(%s) = %v (%v)", raw, back, err)
		}
	}
	if _, err := (Chunking{fixed: MaxChunkBytes + 1}).MarshalText(); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("invalid Chunking.MarshalText() = %v", err)
	}
	var badChunking Chunking
	if err := json.Unmarshal([]byte(`"fixed-0"`), &badChunking); err == nil {
		t.Fatal("json.Unmarshal fixed-0 succeeded")
	}

	// D6: private-field compound structs must explicitly fail JSON marshal/unmarshal
	// instead of silently emitting or accepting "{}".
	file := must[*FileList](t)(NewFileList(HashAlgSHA256, []ChunkRef{chunkOf(1, 5)}))
	fileBranch := must[*FileBranch](t)(file.Open(0, 1))
	entry := plainEntry(t, "a", file.Target())
	folder := must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{entry}))
	folderBranch := must[*FolderBranch](t)(folder.Open(0, 1))
	record := must[*Record](t)(NewRecord(folder.Target(), Totals{Chunks: 1, ChunkBytes: 5, ListBytes: 36 + folder.EncodedLen()}, FastCDCV1, ExtraData{}))
	extra := must[ExtraData](t)(ExtraData{}.WithText("k", "v"))

	for name, val := range map[string]any{
		"ExtraData":     extra,
		"*ExtraData":    &extra,
		"Entry":         entry,
		"*Entry":        &entry,
		"FileList":      *file,
		"*FileList":     file,
		"FileBranch":    *fileBranch,
		"*FileBranch":   fileBranch,
		"FolderList":    *folder,
		"*FolderList":   folder,
		"FolderBranch":  *folderBranch,
		"*FolderBranch": folderBranch,
		"Record":        *record,
		"*Record":       record,
	} {
		if raw, err := json.Marshal(val); err == nil {
			t.Errorf("json.Marshal(%s) succeeded with %s, want error", name, raw)
		}
	}
	for name, dst := range map[string]any{
		"ExtraData":    &ExtraData{},
		"Entry":        &Entry{},
		"FileList":     &FileList{},
		"FileBranch":   &FileBranch{},
		"FolderList":   &FolderList{},
		"FolderBranch": &FolderBranch{},
		"Record":       &Record{},
	} {
		if err := json.Unmarshal([]byte(`{}`), dst); err == nil {
			t.Errorf("json.Unmarshal({}, %s) succeeded, want error", name)
		}
	}
}

func TestMutatingExportedFastCDCV1DoesNotAffectInternalParsing(t *testing.T) {
	// B-03: internal code must construct Chunking values directly instead of reading mutable exported vars.
	saved := FastCDCV1
	saved256k := FastCDC256kV1
	defer func() {
		FastCDCV1 = saved
		FastCDC256kV1 = saved256k
	}()
	FastCDCV1 = must[Chunking](t)(FixedChunking(16))
	FastCDC256kV1 = must[Chunking](t)(FixedChunking(32))

	parsed, err := ChunkingFromTag([]byte(ChunkingFastCDCV1))
	if err != nil {
		t.Fatal(err)
	}
	if _, isFixed := parsed.Fixed(); isFixed || parsed.Tag() != ChunkingFastCDCV1 {
		t.Fatalf("ChunkingFromTag(fastcdc-v1) returned %v after FastCDCV1 mutation", parsed)
	}
	parsed256k, err := ChunkingFromTag([]byte(ChunkingFastCDC256kV1))
	if err != nil {
		t.Fatal(err)
	}
	if _, isFixed := parsed256k.Fixed(); isFixed || parsed256k.Tag() != ChunkingFastCDC256kV1 {
		t.Fatalf("ChunkingFromTag(fastcdc-256k-v1) returned %v after FastCDC256kV1 mutation", parsed256k)
	}
}
