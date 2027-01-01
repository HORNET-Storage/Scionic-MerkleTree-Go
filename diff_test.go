package scionic

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// What changed between two trees.
//
// A tree keeps a folder once, however many places the folder has in it. So
// a small tree can stand for a very large one, and whatever goes through a
// tree place by place has to know when to stop. Checking a tree, taking it
// in and sending it go through each folder once, and need no such care.
// Writing a tree out is in read_test.go. Listing what changed between two
// trees is here.

func sameChange(left, right Change) bool {
	return left.Kind == right.Kind && left.Path == right.Path && left.Old.Equal(right.Old) && left.New.Equal(right.New)
}

// writeFiles writes files under a folder that is there: each name may hold
// slashes.
func writeFiles(t *testing.T, folder string, files map[string][]byte) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(folder, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o666); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEachChangeIsListedOnceByItsPath(t *testing.T) {
	folder := writeTree(t, sampleFiles())
	options := BuildOptions{Chunking: smallChunks(t)}
	store := NewMemoryStore()
	old := must[Root](t)(Build(store, folder, options))
	if changes := must[[]Change](t)(Diff(store, old, old)); len(changes) != 0 {
		t.Fatalf("a tree differs from itself: %+v", changes)
	}
	// One chunk of a file changes.
	model := corpusBytes("model", 1000)
	copy(model[320:336], corpusBytes("changed", 16))
	// A file gets another name.
	if err := os.Rename(filepath.Join(folder, "readme.txt"), filepath.Join(folder, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	// A folder comes, with two files in it, and a folder goes.
	if err := os.RemoveAll(filepath.Join(folder, "data")); err != nil {
		t.Fatal(err)
	}
	// A file becomes a folder of the same name.
	if err := os.Remove(filepath.Join(folder, "empty.bin")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, folder, map[string][]byte{
		"weights/model.bin": model,
		"more/one.bin":      corpusBytes("one", 40),
		"more/two.bin":      corpusBytes("two", 40),
		"empty.bin/inside":  []byte("no longer empty"),
	})
	new := must[Root](t)(Build(store, folder, options))
	changes := must[[]Change](t)(Diff(store, old, new))
	type listed struct {
		path string
		what ChangeKind
	}
	var got []listed
	for _, change := range changes {
		got = append(got, listed{change.Path, change.Kind})
	}
	want := []listed{
		{"data", ChangeRemoved},
		{"empty.bin", ChangeRemoved},
		{"empty.bin", ChangeAdded},
		{"more", ChangeAdded},
		{"notes.txt", ChangeAdded},
		{"readme.txt", ChangeRemoved},
		{"weights/model.bin", ChangeChanged},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%+v", got)
	}
	at := func(root Root, path string) Entry {
		t.Helper()
		entry, found, err := Lookup(store, root, path)
		if err != nil || !found {
			t.Fatalf("%q: %v %v", path, found, err)
		}
		return entry
	}
	for _, change := range changes {
		switch change.Kind {
		case ChangeAdded:
			if !change.New.Equal(at(new, change.Path)) || !change.Old.Equal(Entry{}) {
				t.Fatalf("%s: what was added is not what the new tree has there", change.Path)
			}
		case ChangeRemoved:
			if !change.Old.Equal(at(old, change.Path)) || !change.New.Equal(Entry{}) {
				t.Fatalf("%s: what was removed is not what the old tree had there", change.Path)
			}
		case ChangeChanged:
			if !change.Old.Equal(at(old, change.Path)) || !change.New.Equal(at(new, change.Path)) ||
				change.Old.Hash() == change.New.Hash() || change.Old.Kind() != KindFile ||
				change.Old.Size() != 1000 || change.New.Size() != 1000 {
				t.Fatalf("%s: what changed is not what the two trees have there", change.Path)
			}
		}
	}
	// The file that got another name is the same file.
	if changes[4].New.Target() != changes[5].Old.Target() {
		t.Fatal("the file that got another name is another file")
	}
	// The other way round, what was added is removed.
	back := must[[]Change](t)(Diff(store, new, old))
	if len(back) != len(changes) || back[3].Kind != ChangeRemoved || back[3].Path != "more" {
		t.Fatalf("%+v", back)
	}
	// What is the same in both trees is not read: the comparison works
	// without the folder that did not change, and without any file.
	store.Remove(StoredFolderList, at(new, "weights/shards").Hash())
	for _, kind := range []Stored{StoredFileList, StoredChunk} {
		for _, hash := range store.Hashes(kind) {
			store.Remove(kind, hash)
		}
	}
	if again := must[[]Change](t)(Diff(store, old, new)); !slices.EqualFunc(again, changes, sameChange) {
		t.Fatal("without what did not change, the changes are others")
	}
	// A folder that did change is needed.
	store.Remove(StoredFolderList, at(new, "weights").Hash())
	if _, err := Diff(store, old, new); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
}

func TestExtraDataThatChangedIsAChange(t *testing.T) {
	folder := writeTree(t, sampleFiles())
	store := NewMemoryStore()
	tagged := func(tag string) Root {
		t.Helper()
		return must[Root](t)(BuildWith(store, folder, BuildOptions{Chunking: smallChunks(t)}, func(_, name string, _ Kind) (ExtraData, error) {
			if name == "weights" || name == "readme.txt" {
				return ExtraData{}.WithText("tag", tag)
			}
			return ExtraData{}, nil
		}))
	}
	old, new := tagged("one"), tagged("two")
	if old == new {
		t.Fatal("two trees with other extra data have one root")
	}
	changes := must[[]Change](t)(Diff(store, old, new))
	if len(changes) != 2 || changes[0].Path != "readme.txt" || changes[1].Path != "weights" {
		t.Fatalf("%+v", changes)
	}
	for _, change := range changes {
		// The thing itself is the same. What is said about it differs.
		was, _ := change.Old.Extra().Text("tag")
		is, _ := change.New.Extra().Text("tag")
		if change.Kind != ChangeChanged || change.Old.Target() != change.New.Target() || was != "one" || is != "two" {
			t.Fatalf("%+v", change)
		}
	}
}

func TestTreesWithAFileOnTopHaveNoEntriesToCompare(t *testing.T) {
	store := NewMemoryStore()
	builder := NewBuilder(store, smallChunks(t))
	one := must[Target](t)(builder.FileFromBytes([]byte("one")))
	two := must[Target](t)(builder.FileFromBytes([]byte("two")))
	folder := must[Target](t)(builder.Folder(nil))
	finish := func(top Target, extra ExtraData) Root {
		t.Helper()
		return must[Root](t)(NewBuilder(store, smallChunks(t)).Finish(top, extra))
	}
	first, second, empty := finish(one, ExtraData{}), finish(two, ExtraData{}), finish(folder, ExtraData{})
	// The same file under two records is the same tree to compare.
	firstAgain := finish(one, must[ExtraData](t)(ExtraData{}.WithText("name", "again")))
	if first == firstAgain {
		t.Fatal("two records have one root")
	}
	if changes := must[[]Change](t)(Diff(store, first, firstAgain)); len(changes) != 0 {
		t.Fatalf("%+v", changes)
	}
	for _, pair := range [][2]Root{{first, second}, {first, empty}, {empty, second}} {
		if _, err := Diff(store, pair[0], pair[1]); !errors.Is(err, ErrInvalidData) {
			t.Fatal(err)
		}
	}
	if changes := must[[]Change](t)(Diff(store, empty, empty)); len(changes) != 0 {
		t.Fatalf("%+v", changes)
	}
}

// doubled gives a folder with one file, under so many folders that each
// hold the one below under two names.
func doubled(t *testing.T, builder *Builder, content string, levels int) Target {
	t.Helper()
	file := must[Target](t)(builder.FileFromBytes([]byte(content)))
	folder := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "x", file)}))
	for range levels {
		folder = must[Target](t)(builder.Folder([]Entry{plainEntry(t, "a", folder), plainEntry(t, "b", folder)}))
	}
	return folder
}

func TestTwoSmallTreesThatDifferAtMorePlacesThanAListHoldsAreRefused(t *testing.T) {
	store := NewMemoryStore()
	builder := NewBuilder(store, smallChunks(t))
	finish := func(top Target) Root {
		t.Helper()
		return must[Root](t)(NewBuilder(store, smallChunks(t)).Finish(top, ExtraData{}))
	}
	// Two trees of 41 small folders each. They differ in one file, and that
	// file has 2^40 places.
	old, new := finish(doubled(t, builder, "old", 40)), finish(doubled(t, builder, "new", 40))
	if store.Count(StoredFolderList) != 82 {
		t.Fatalf("the two trees are %d folders", store.Count(StoredFolderList))
	}
	// The search stops soon after it has found more than it may list.
	_, err := DiffWithin(store, old, new, 10_000)
	var told *Error
	if !errors.Is(err, ErrLimitExceeded) || !errors.As(err, &told) || told.Limit != 10_000 || told.Requested <= 10_000 || told.Requested >= 11_000 {
		t.Fatal(err)
	}
	// Left to itself, it lists a million changes and no more.
	if DefaultMaxChanges != 1_000_000 {
		t.Fatal(DefaultMaxChanges)
	}
	if changes := must[[]Change](t)(Diff(store, old, old)); len(changes) != 0 {
		t.Fatalf("a tree differs from itself at %d places", len(changes))
	}
	// Ten levels of it are 1,024 places, and are listed.
	builder = NewBuilder(store, smallChunks(t))
	old, new = finish(doubled(t, builder, "old", 10)), finish(doubled(t, builder, "new", 10))
	changes := must[[]Change](t)(Diff(store, old, new))
	if len(changes) != 1024 || changes[0].Path != "a/a/a/a/a/a/a/a/a/a/x" || changes[1023].Path != "b/b/b/b/b/b/b/b/b/b/x" {
		t.Fatalf("%d changes", len(changes))
	}
	if within := must[[]Change](t)(DiffWithin(store, old, new, 1024)); !slices.EqualFunc(within, changes, sameChange) {
		t.Fatal("within a limit that is just enough, the changes are others")
	}
	if _, err := DiffWithin(store, old, new, 1023); !errors.Is(err, ErrLimitExceeded) {
		t.Fatal(err)
	}
}

func TestALimitOnChangesIsHeldExactly(t *testing.T) {
	folder := writeTree(t, sampleFiles())
	options := BuildOptions{Chunking: smallChunks(t)}
	store := NewMemoryStore()
	old := must[Root](t)(Build(store, folder, options))
	if err := os.Remove(filepath.Join(folder, "readme.txt")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, folder, map[string][]byte{"weights/new.bin": []byte("new"), "data/new.bin": []byte("new")})
	new := must[Root](t)(Build(store, folder, options))
	if changes := must[[]Change](t)(Diff(store, old, new)); len(changes) != 3 {
		t.Fatalf("%+v", changes)
	}
	if changes := must[[]Change](t)(DiffWithin(store, old, new, 3)); len(changes) != 3 {
		t.Fatalf("%+v", changes)
	}
	for most := -1; most < 3; most++ {
		if _, err := DiffWithin(store, old, new, most); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("%d: %v", most, err)
		}
	}
}

func TestDiffSupportsSHA3_512AndRefusesCrossAlgorithm(t *testing.T) {
	folder := writeTree(t, sampleFiles())
	store := NewMemoryStore()
	old256 := must[Root](t)(Build(store, folder, BuildOptions{Chunking: smallChunks(t), Hash: HashAlgSHA256}))
	old512 := must[Root](t)(Build(store, folder, BuildOptions{Chunking: smallChunks(t), Hash: HashAlgSHA3_512}))
	if err := os.Remove(filepath.Join(folder, "readme.txt")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, folder, map[string][]byte{"notes.txt": []byte("hello sha3")})
	new512 := must[Root](t)(Build(store, folder, BuildOptions{Chunking: smallChunks(t), Hash: HashAlgSHA3_512}))

	changes := must[[]Change](t)(Diff(store, old512, new512))
	if len(changes) != 2 || changes[0].Path != "notes.txt" || changes[0].Kind != ChangeAdded ||
		changes[1].Path != "readme.txt" || changes[1].Kind != ChangeRemoved {
		t.Fatalf("unexpected SHA3-512 diff: %+v", changes)
	}
	if _, err := Diff(store, old256, old512); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("Diff across SHA-256 and SHA3-512 was not refused: %v", err)
	}
	if _, err := Diff(store, old512, old256); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("Diff across SHA3-512 and SHA-256 was not refused: %v", err)
	}
	if _, err := Diff(store, Root{}, old512); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("Diff with zero old root was not refused: %v", err)
	}
	if _, err := Diff(store, old512, Root{}); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("Diff with zero new root was not refused: %v", err)
	}
}

func TestDiffRejectsMismatchedFolderSizeWithoutExponentialBlowup(t *testing.T) {
	store := NewMemoryStore()
	builder := NewBuilder(store, smallChunks(t))
	file := must[Target](t)(builder.FileFromBytes([]byte("hello")))
	leaf := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "f", file)}))
	oldCur := leaf
	for range 24 {
		oldCur = must[Target](t)(builder.Folder([]Entry{
			plainEntry(t, "a", oldCur),
			plainEntry(t, "b", oldCur),
		}))
	}
	oldRoot := must[Root](t)(builder.Finish(oldCur, ExtraData{}))

	// Forge an unverified second tree whose inner folder claims size + 1 for the same hash.
	lyingLeaf := Target{
		Kind: KindFolder,
		Hash: leaf.Hash,
		Size: leaf.Size + 1,
	}
	newCur := lyingLeaf
	for range 24 {
		list := must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{
			plainEntry(t, "a", newCur),
			plainEntry(t, "b", newCur),
		}))
		if err := store.Put(StoredFolderList, list.Hash(), list.Encode()); err != nil {
			t.Fatal(err)
		}
		newCur = list.Target()
	}
	forgedRecord := must[*Record](t)(NewRecord(newCur, Totals{}, smallChunks(t), ExtraData{})).Encode()
	newRoot := RootOfRecord(HashAlgSHA256, forgedRecord)
	if err := store.Put(StoredRecord, newRoot.Hash(), forgedRecord); err != nil {
		t.Fatal(err)
	}

	// Must reject on the mismatched size immediately instead of recursing 2^24 times.
	if _, err := DiffWithin(store, oldRoot, newRoot, 10); !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("DiffWithin with mismatched folder size = %v, want ErrSizeMismatch", err)
	}
}

func TestDiffBoundsChangeBytesAndMemoizesRepeatedFolderPairs(t *testing.T) {
	store := NewMemoryStore()
	builder := NewBuilder(store, smallChunks(t))
	f1 := must[Target](t)(builder.FileFromBytes([]byte("v1")))
	f2 := must[Target](t)(builder.FileFromBytes([]byte("v2")))
	var bigExtra ExtraData
	for i := range 30 {
		bigExtra = must[ExtraData](t)(bigExtra.With(fmt.Sprintf("k%02d", i), bytes.Repeat([]byte{'x'}, 1000)))
	}
	// 1 changed entry with ~30 KB extra data (~60 KB per ChangeChanged).
	oldLeaf := must[Target](t)(builder.Folder([]Entry{must[Entry](t)(NewEntry("item", f1, bigExtra))}))
	newLeaf := must[Target](t)(builder.Folder([]Entry{must[Entry](t)(NewEntry("item", f2, bigExtra))}))

	oldCur, newCur := oldLeaf, newLeaf
	// 2^12 = 4,096 places -> 4,096 * 60 KB = ~240 MB > 64 MiB byte cap.
	for range 12 {
		oldCur = must[Target](t)(builder.Folder([]Entry{
			plainEntry(t, "a", oldCur),
			plainEntry(t, "b", oldCur),
		}))
		newCur = must[Target](t)(builder.Folder([]Entry{
			plainEntry(t, "a", newCur),
			plainEntry(t, "b", newCur),
		}))
	}
	oldRoot := must[Root](t)(NewBuilder(store, smallChunks(t)).Finish(oldCur, ExtraData{}))
	newRoot := must[Root](t)(NewBuilder(store, smallChunks(t)).Finish(newCur, ExtraData{}))

	// Small count limit succeeds cleanly with memoization.
	smallOld, smallNew := oldLeaf, newLeaf
	for range 4 {
		smallOld = must[Target](t)(builder.Folder([]Entry{
			plainEntry(t, "a", smallOld),
			plainEntry(t, "b", smallOld),
		}))
		smallNew = must[Target](t)(builder.Folder([]Entry{
			plainEntry(t, "a", smallNew),
			plainEntry(t, "b", smallNew),
		}))
	}
	sOld := must[Root](t)(NewBuilder(store, smallChunks(t)).Finish(smallOld, ExtraData{}))
	sNew := must[Root](t)(NewBuilder(store, smallChunks(t)).Finish(smallNew, ExtraData{}))
	if changes := must[[]Change](t)(DiffWithin(store, sOld, sNew, 100)); len(changes) != 16 {
		t.Fatalf("small DAG diff returned %d changes, want 16", len(changes))
	}

	// Byte cap triggers before RAM can explode, even when count limit is 1,000,000.
	if _, err := Diff(store, oldRoot, newRoot); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("Diff over 64 MiB byte cap = %v, want ErrLimitExceeded", err)
	}
}

type leafReadCounterStore struct {
	*MemoryStore
	watch Hash
	reads atomic.Int64
}

func (s *leafReadCounterStore) Get(kind Stored, hash Hash) ([]byte, bool, error) {
	if kind == StoredFolderList && hash == s.watch {
		s.reads.Add(1)
	}
	return s.MemoryStore.Get(kind, hash)
}

func TestDiffBoundsDepthAndEvictsFullPairCache(t *testing.T) {
	store := NewMemoryStore()
	fixed := smallChunks(t)
	builder := NewBuilder(store, fixed)

	// Part A: Depth boundary (MaxFolderDepth allowed, MaxFolderDepth+1 refused)
	// and wide fan-out with long names.
	fOld := must[Target](t)(builder.FileFromBytes([]byte("old")))
	fNew := must[Target](t)(builder.FileFromBytes([]byte("new")))
	curOld := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "leaf", fOld)}))
	curNew := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "leaf", fNew)}))
	for range MaxFolderDepth - 1 {
		curOld = must[Target](t)(builder.Folder([]Entry{plainEntry(t, "d", curOld)}))
		curNew = must[Target](t)(builder.Folder([]Entry{plainEntry(t, "d", curNew)}))
	}
	exactOld := must[Root](t)(builder.Finish(curOld, ExtraData{}))
	exactNew := must[Root](t)(builder.Finish(curNew, ExtraData{}))
	changes := must[[]Change](t)(Diff(store, exactOld, exactNew))
	wantPath := strings.Repeat("d/", MaxFolderDepth-1) + "leaf"
	if len(changes) != 1 || changes[0].Path != wantPath || changes[0].Kind != ChangeChanged {
		t.Fatalf("depth %d diff = %+v, want 1 change at %q", MaxFolderDepth, changes, wantPath)
	}

	// One deeper level (depth MaxFolderDepth+1) exceeds MaxFolderDepth even if
	// stored directly in unverified records.
	tooDeepOldList := must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "d", curOld)}))
	tooDeepNewList := must[*FolderList](t)(NewFolderList(HashAlgSHA256, []Entry{plainEntry(t, "d", curNew)}))
	_ = store.Put(StoredFolderList, tooDeepOldList.Hash(), tooDeepOldList.Encode())
	_ = store.Put(StoredFolderList, tooDeepNewList.Hash(), tooDeepNewList.Encode())
	deepOldRec := must[*Record](t)(NewRecord(tooDeepOldList.Target(), Totals{}, fixed, ExtraData{}))
	deepNewRec := must[*Record](t)(NewRecord(tooDeepNewList.Target(), Totals{}, fixed, ExtraData{}))
	_ = store.Put(StoredRecord, deepOldRec.Root().Hash(), deepOldRec.Encode())
	_ = store.Put(StoredRecord, deepNewRec.Root().Hash(), deepNewRec.Encode())
	var told *Error
	if _, err := Diff(store, deepOldRec.Root(), deepNewRec.Root()); !errors.Is(err, ErrTooDeep) || !errors.As(err, &told) || told.Limit != MaxFolderDepth {
		t.Fatalf("depth %d diff = %v, want ErrTooDeep(Limit=%d)", MaxFolderDepth+1, err, MaxFolderDepth)
	}

	// Wide fan-out with 200-byte names: DiffWithin stops early and full Diff
	// yields every path cleanly using the single reusable path buffer.
	wideLeafOld := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "x", fOld)}))
	wideLeafNew := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "x", fNew)}))
	pad := strings.Repeat("p", 196)
	wideOldEntries := make([]Entry, 256)
	wideNewEntries := make([]Entry, 256)
	for i := range 256 {
		name := fmt.Sprintf("%04d%s", i, pad)
		wideOldEntries[i] = plainEntry(t, name, wideLeafOld)
		wideNewEntries[i] = plainEntry(t, name, wideLeafNew)
	}
	wideOldRoot := must[Root](t)(builder.Finish(must[Target](t)(builder.Folder(wideOldEntries)), ExtraData{}))
	wideNewRoot := must[Root](t)(builder.Finish(must[Target](t)(builder.Folder(wideNewEntries)), ExtraData{}))
	if _, err := DiffWithin(store, wideOldRoot, wideNewRoot, 5); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("wide DiffWithin(5) = %v, want ErrLimitExceeded", err)
	}
	wideChanges := must[[]Change](t)(Diff(store, wideOldRoot, wideNewRoot))
	if len(wideChanges) != 256 || wideChanges[0].Path != "0000"+pad+"/x" || wideChanges[255].Path != "0255"+pad+"/x" {
		t.Fatalf("wide diff returned %d changes (first=%q last=%q)", len(wideChanges), wideChanges[0].Path, wideChanges[len(wideChanges)-1].Path)
	}

	// Part B: Fill pairCache to exact 64 MiB (maxPairCacheBytes) while staying
	// under maxDiffBytes, then traverse thousands of references to one repeated
	// child pair. Because pairCache clears when full instead of freezing, the
	// repeated child pair is read from the store once rather than per reference.
	var bigExtra ExtraData
	val := bytes.Repeat([]byte{'v'}, MaxExtraValueBytes)
	for i := range MaxExtraValues {
		key := fmt.Sprintf("k%02d%s", i, strings.Repeat("x", MaxExtraNameBytes-3))
		bigExtra = must[ExtraData](t)(bigExtra.With(key, val))
	}
	emptyFile := must[Target](t)(builder.FileFromBytes(nil))
	emptyFolder := must[Target](t)(builder.Folder(nil))

	const fillerCount = 900
	filler1Entries := make([]Entry, fillerCount)
	filler2Entries := make([]Entry, fillerCount)
	for i := range fillerCount {
		filler1Entries[i] = must[Entry](t)(NewEntry(fmt.Sprintf("a%03d", i), emptyFile, bigExtra))
		filler2Entries[i] = must[Entry](t)(NewEntry(fmt.Sprintf("b%03d", i), emptyFile, bigExtra))
	}
	filler1 := must[Target](t)(builder.Folder(filler1Entries))
	filler2 := must[Target](t)(builder.Folder(filler2Entries))

	topApprox := uint64(3 * (1 + 160)) // subfolders "a", "b", "c"
	fillerApprox := uint64(fillerCount) * uint64(filler1Entries[0].EncodedLen())
	used := topApprox + 2*fillerApprox
	if used >= maxPairCacheBytes {
		t.Fatalf("filler setup exceeded maxPairCacheBytes: %d >= %d", used, maxPairCacheBytes)
	}
	rem := maxPairCacheBytes - used

	// Size fan's subfolders so pairCacheBytes lands at exactly maxPairCacheBytes
	// before descending into the repeated child pair (leafOld, emptyFolder).
	const baseSubCost = 5 + 160 // 5-byte name + 160 overhead per childPair
	fanCount := int(rem / baseSubCost)
	extraNamePad := int(rem % baseSubCost)
	if fanCount < 1000 {
		t.Fatalf("expected large fanCount, got %d", fanCount)
	}

	leafOld := must[Target](t)(builder.Folder([]Entry{plainEntry(t, "x", emptyFile)}))
	fanOldEntries := make([]Entry, fanCount)
	fanNewEntries := make([]Entry, fanCount)
	for i := range fanCount {
		name := fmt.Sprintf("%05d", i)
		if i == fanCount-1 {
			name += strings.Repeat("z", extraNamePad)
		}
		fanOldEntries[i] = plainEntry(t, name, leafOld)
		fanNewEntries[i] = plainEntry(t, name, emptyFolder)
	}
	fanOld := must[Target](t)(builder.Folder(fanOldEntries))
	fanNew := must[Target](t)(builder.Folder(fanNewEntries))

	cacheOldTop := must[Target](t)(builder.Folder([]Entry{
		plainEntry(t, "a", emptyFolder),
		plainEntry(t, "b", emptyFolder),
		plainEntry(t, "c", fanOld),
	}))
	cacheNewTop := must[Target](t)(builder.Folder([]Entry{
		plainEntry(t, "a", filler1),
		plainEntry(t, "b", filler2),
		plainEntry(t, "c", fanNew),
	}))
	cacheOldRoot := must[Root](t)(builder.Finish(cacheOldTop, ExtraData{}))
	cacheNewRoot := must[Root](t)(builder.Finish(cacheNewTop, ExtraData{}))

	counting := &leafReadCounterStore{MemoryStore: store, watch: leafOld.Hash}
	evictChanges := must[[]Change](t)(Diff(counting, cacheOldRoot, cacheNewRoot))
	wantTotal := 2*fillerCount + fanCount
	if len(evictChanges) != wantTotal {
		t.Fatalf("eviction diff returned %d changes, want %d", len(evictChanges), wantTotal)
	}
	if reads := counting.reads.Load(); reads != 1 {
		t.Fatalf("repeated child pair read %d times after 64 MiB cache fill, want 1", reads)
	}
}
