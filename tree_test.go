package scionic

import (
	"crypto/sha256"
	"crypto/sha3"
	"fmt"
	"math"
	"slices"
	"testing"
)

// The classic tree over a list, held to its rule.

var bothAlgs = []HashAlg{HashAlgSHA256, HashAlgSHA3_512}

// leafNode is a leaf for tests: a hash and a size that follow from a number.
func leafNode(alg HashAlg, seed int) Node {
	return Node{Hash: HashOf(alg, be64(uint64(seed))), Size: uint64(seed%7) + 1}
}

// fileLeaves is a file's list of count items.
func fileLeaves(alg HashAlg, count int) []leaf {
	leaves := make([]leaf, count)
	for index := range leaves {
		leaves[index] = leaf{node: leafNode(alg, index)}
	}
	return leaves
}

// folderLeaves is a folder's list with these names, in this order.
func folderLeaves(alg HashAlg, names ...string) []leaf {
	leaves := make([]leaf, len(names))
	for index, name := range names {
		leaves[index] = leaf{node: leafNode(alg, index), name: name}
	}
	return leaves
}

// sortedFolder is a folder's list of count entries, sorted by name.
func sortedFolder(alg HashAlg, count int) []leaf {
	leaves := make([]leaf, count)
	for index := range leaves {
		leaves[index] = leaf{node: leafNode(alg, index), name: fmt.Sprintf("name-%04d", index)}
	}
	return leaves
}

// byTheRule is the rule as it is written, with no stack and no kept levels.
func byTheRule(t *testing.T, alg HashAlg, kind listKind, leaves []leaf, offset, width int) Node {
	t.Helper()
	if width == 1 {
		return leaves[offset].node
	}
	leftWidth := 1
	for leftWidth*2 < width {
		leftWidth *= 2
	}
	left := byTheRule(t, alg, kind, leaves, offset, leftWidth)
	right := byTheRule(t, alg, kind, leaves, offset+leftWidth, width-leftWidth)
	return must[Node](t)(fork(alg, kind, left, uint64(leftWidth), right, uint64(width-leftWidth), leaves[offset+leftWidth].name))
}

// numbers is a small generator of numbers that repeats from run to run.
type numbers uint64

func (n *numbers) next(below int) int {
	*n ^= *n << 13
	*n ^= *n >> 7
	*n ^= *n << 17
	return int(uint64(*n) % uint64(below))
}

// sizeBefore is the bytes of content before the item at start.
func sizeBefore(leaves []leaf, start int) uint64 {
	var before uint64
	for _, leaf := range leaves[:start] {
		before += leaf.node.Size
	}
	return before
}

var bothKinds = []struct {
	kind listKind
	name string
	list func(alg HashAlg, count int) []leaf
}{
	{fileTree, "a file", fileLeaves},
	{folderTree, "a folder", sortedFolder},
}

func TestAListIsHalvedAtTheLargestPowerOfTwoBelowItsLength(t *testing.T) {
	for _, pair := range [][2]uint64{{2, 1}, {3, 2}, {4, 2}, {5, 4}, {6, 4}, {7, 4}, {8, 4}, {9, 8}, {16, 8}, {17, 16}} {
		if got := split(pair[0]); got != pair[1] {
			t.Fatalf("a list of %d is halved at %d", pair[0], got)
		}
	}
	if split(MaxListItems) != MaxListItems/2 || split(MaxListItems+1) != MaxListItems {
		t.Fatal("the longest list is not halved at half its length")
	}
	if split(math.MaxUint64) != 1<<63 {
		t.Fatal("the widest number is not halved at the largest power of two")
	}
}

func TestAForkHashesExactlyTheBytesTheFormatNames(t *testing.T) {
	for _, alg := range bothAlgs {
		left, right := leafNode(alg, 1), leafNode(alg, 2)
		fixedLen := 33 + 2*alg.DigestLen()
		message := joined([]byte{0x01}, left.Hash.Bytes(), be64(left.Size), be64(4), right.Hash.Bytes(), be64(right.Size), be64(3))
		if len(message) != fixedLen {
			t.Fatalf("%s: got %d, want %d", alg, len(message), fixedLen)
		}
		sum := func(data []byte) Hash {
			if alg == HashAlgSHA256 {
				return HashFromSHA256(sha256.Sum256(data))
			}
			return HashFromSHA3_512(sha3.Sum512(data))
		}
		file := must[Node](t)(fork(alg, fileTree, left, 4, right, 3, "ignored"))
		if file.Hash != sum(message) || file.Size != left.Size+right.Size {
			t.Fatalf("%s: a file's fork is not the hash of the bytes the format names", alg)
		}
		// The same two halves over another number of items are another fork.
		if other := must[Node](t)(fork(alg, fileTree, left, 4, right, 2, "ignored")); other.Hash == file.Hash {
			t.Fatalf("%s: a fork does not cover the number of its items", alg)
		}
		// The two halves the other way round are another fork too.
		if other := must[Node](t)(fork(alg, fileTree, right, 3, left, 4, "ignored")); other.Hash == file.Hash {
			t.Fatalf("%s: a fork does not cover the order of its halves", alg)
		}
		message[0] = 0x03
		message = append(message, "right-half"...)
		folder := must[Node](t)(fork(alg, folderTree, left, 4, right, 3, "right-half"))
		if folder.Hash != sum(message) || folder.Hash == file.Hash {
			t.Fatalf("%s: a folder's fork is not the hash of the bytes the format names", alg)
		}
		// The longest name there can be fits the room that a fork is hashed in
		// (416 bytes for SHA3-512 with a 255-byte name).
		longest := string(make([]byte, MaxNameBytes))
		long := must[Node](t)(fork(alg, folderTree, left, 4, right, 3, longest))
		if long.Hash != sum(append(message[:fixedLen:fixedLen], longest...)) {
			t.Fatalf("%s: a fork with the longest name is not the hash of its bytes", alg)
		}
	}
	// Cross-algorithm halves are refused.
	l256, r512 := leafNode(HashAlgSHA256, 1), leafNode(HashAlgSHA3_512, 2)
	if _, err := fork(HashAlgSHA256, fileTree, l256, 1, r512, 1, ""); err == nil {
		t.Fatal("fork accepted mismatched right algorithm")
	}
	if _, err := fork(HashAlgSHA3_512, fileTree, l256, 1, r512, 1, ""); err == nil {
		t.Fatal("fork accepted mismatched left algorithm")
	}
}

func TestTheTopOfAListFollowsTheRuleAtEveryLength(t *testing.T) {
	for _, alg := range bothAlgs {
		for _, of := range bothKinds {
			wantEmpty := emptyListNode(alg)
			if top := must[Node](t)(topOf(alg, of.kind, nil)); top != wantEmpty {
				t.Fatalf("%s %s with nothing in it has wrong empty top", alg, of.name)
			}
			empty := must[*listTree](t)(buildListTree(alg, of.kind, nil))
			if top := must[Node](t)(empty.top()); top != wantEmpty || empty.count() != 0 {
				t.Fatalf("%s %s with nothing in it has wrong kept empty top", alg, of.name)
			}
			for count := 1; count <= 70; count++ {
				leaves := of.list(alg, count)
				expected := byTheRule(t, alg, of.kind, leaves, 0, count)
				if top := must[Node](t)(topOf(alg, of.kind, leaves)); top != expected {
					t.Fatalf("%s %s of %d is not hashed by the rule", alg, of.name, count)
				}
				tree := must[*listTree](t)(buildListTree(alg, of.kind, leaves))
				if top := must[Node](t)(tree.top()); top != expected || tree.count() != uint64(count) {
					t.Fatalf("%s %s of %d that is kept is not hashed by the rule", alg, of.name, count)
				}
			}
		}
	}
}

func TestAListOfOneIsItsLeafAndALongerListIsNeverOneOfItsLeaves(t *testing.T) {
	for _, alg := range bothAlgs {
		leaves := fileLeaves(alg, 3)
		if top := must[Node](t)(topOf(alg, fileTree, leaves[:1])); top != leaves[0].node {
			t.Fatalf("%s: a list of one is not its leaf", alg)
		}
		top := must[Node](t)(topOf(alg, fileTree, leaves))
		var size uint64
		for _, leaf := range leaves {
			if leaf.node.Hash == top.Hash {
				t.Fatalf("%s: a longer list is one of its leaves", alg)
			}
			size += leaf.node.Size
		}
		if top.Size != size {
			t.Fatalf("%s: the list holds %d bytes, and its leaves %d", alg, top.Size, size)
		}
	}
}

func TestTheSameItemsInAnotherOrderOrNumberGiveAnotherTop(t *testing.T) {
	leaves := fileLeaves(HashAlgSHA256, 6)
	top := must[Node](t)(topOf(HashAlgSHA256, fileTree, leaves))
	// A last item that is listed twice is a longer list, not the same one.
	repeated := append(slices.Clone(leaves), leaves[5])
	if must[Node](t)(topOf(HashAlgSHA256, fileTree, repeated)).Hash == top.Hash {
		t.Fatal("a list with its last item twice is the same list")
	}
	if must[Node](t)(topOf(HashAlgSHA256, fileTree, leaves[:5])).Hash == top.Hash {
		t.Fatal("a list without its last item is the same list")
	}
	leaves[1], leaves[2] = leaves[2], leaves[1]
	if must[Node](t)(topOf(HashAlgSHA256, fileTree, leaves)).Hash == top.Hash {
		t.Fatal("a list in another order is the same list")
	}
	// The same leaves as a folder's entries are another thing than as a
	// file's chunks.
	file := fileLeaves(HashAlgSHA256, 4)
	folder := sortedFolder(HashAlgSHA256, 4)
	if must[Node](t)(topOf(HashAlgSHA256, fileTree, file)).Hash == must[Node](t)(topOf(HashAlgSHA256, folderTree, folder)).Hash {
		t.Fatal("a folder's tree is a file's tree")
	}
}

func TestAFolderListOutOfOrderOrWithANameTwiceHasNoHash(t *testing.T) {
	for _, names := range [][]string{{"b", "a"}, {"a", "a"}, {"a", "c", "b"}, {"a", "b", "b"}} {
		leaves := folderLeaves(HashAlgSHA256, names...)
		if _, err := topOf(HashAlgSHA256, folderTree, leaves); err == nil {
			t.Fatalf("%v has a hash", names)
		}
		if _, err := buildListTree(HashAlgSHA256, folderTree, leaves); err == nil {
			t.Fatalf("%v has a tree", names)
		}
	}
}

func TestEveryBranchOfEveryListOpensAndRebuildsToTheTop(t *testing.T) {
	for _, alg := range bothAlgs {
		for _, of := range bothKinds {
			for count := 1; count <= 33; count++ {
				leaves := of.list(alg, count)
				tree := must[*listTree](t)(buildListTree(alg, of.kind, leaves))
				top := must[Node](t)(tree.top())
				for start := 0; start < count; start++ {
					for end := start + 1; end <= count; end++ {
						what := fmt.Sprintf("%s %s of %d, %d up to %d", alg, of.name, count, start, end)
						nodes := must[[]carried](t)(tree.open(uint64(start), uint64(end)))
						result, err := checkBranch(alg, of.kind, uint64(count), uint64(start), leaves[start:end], nodes)
						if err != nil {
							t.Fatalf("%s: %v", what, err)
						}
						if result.top != top || result.offset != sizeBefore(leaves, start) {
							t.Fatalf("%s rebuilds to another top, or begins at another byte", what)
						}
						// A branch carries a node for each stretch of the list it leaves out,
						// and never more than two for a level.
						if len(nodes) > 2*6 || (start == 0 && end == count && len(nodes) != 0) {
							t.Fatalf("%s carries %d nodes", what, len(nodes))
						}
					}
				}
			}
		}
	}
}

func TestABranchThatIsChangedDoesNotRebuildToTheTop(t *testing.T) {
	for _, alg := range bothAlgs {
		leaves := fileLeaves(alg, 11)
		tree := must[*listTree](t)(buildListTree(alg, fileTree, leaves))
		top := must[Node](t)(tree.top())
		nodes := must[[]carried](t)(tree.open(4, 6))
		// rebuilds says whether a branch rebuilds to the top, and whether it
		// is refused before that.
		rebuilds := func(count, start uint64, opened []leaf, nodes []carried) (toTheTop, refused bool) {
			result, err := checkBranch(alg, fileTree, count, start, opened, nodes)
			return err == nil && result.top == top, err != nil
		}
		if toTheTop, _ := rebuilds(11, 4, leaves[4:6], nodes); !toTheTop {
			t.Fatalf("%s: the branch as it was made does not rebuild to the top", alg)
		}
		notTheTop := func(what string, count, start uint64, opened []leaf, nodes []carried) {
			t.Helper()
			if toTheTop, _ := rebuilds(count, start, opened, nodes); toTheTop {
				t.Fatalf("%s: %s rebuilds to the top", alg, what)
			}
		}
		refused := func(what string, count, start uint64, opened []leaf, nodes []carried) {
			t.Helper()
			if _, refused := rebuilds(count, start, opened, nodes); !refused {
				t.Fatalf("%s: %s is not refused", alg, what)
			}
		}
		// Another item in an opened place, and the same items one place on.
		notTheTop("another item in an opened place", 11, 4, []leaf{leaves[4], leaves[7]}, nodes)
		notTheTop("the same items one place on", 11, 5, leaves[4:6], nodes)
		notTheTop("the same items one place back", 11, 3, leaves[4:6], nodes)
		notTheTop("the same items the other way round", 11, 4, []leaf{leaves[5], leaves[4]}, nodes)
		// The same item with another size.
		resized := leaves[4]
		resized.node.Size++
		notTheTop("an item with another size", 11, 4, []leaf{resized, leaves[5]}, nodes)
		// A carried node with another size, two carried nodes changed about,
		// one too few and one too many.
		for at := range nodes {
			wrongSize := slices.Clone(nodes)
			wrongSize[at].node.Size++
			notTheTop(fmt.Sprintf("carried node %d with another size", at), 11, 4, leaves[4:6], wrongSize)
			wrongHash := slices.Clone(nodes)
			raw := wrongHash[at].node.Hash.Bytes()
			raw[len(raw)-1] ^= 1
			wrongHash[at].node.Hash = must[Hash](t)(HashFromSlice(alg, raw))
			notTheTop(fmt.Sprintf("carried node %d with another hash", at), 11, 4, leaves[4:6], wrongHash)
		}
		if len(nodes) < 2 {
			t.Fatalf("%s: the branch carries %d nodes", alg, len(nodes))
		}
		swapped := slices.Clone(nodes)
		swapped[0], swapped[1] = swapped[1], swapped[0]
		notTheTop("two carried nodes changed about", 11, 4, leaves[4:6], swapped)
		refused("one carried node too few", 11, 4, leaves[4:6], nodes[1:])
		refused("one carried node too few at the end", 11, 4, leaves[4:6], nodes[:len(nodes)-1])
		refused("one carried node too many", 11, 4, leaves[4:6], append(slices.Clone(nodes), nodes[0]))
		// A list that is said to be longer or shorter.
		for _, count := range []uint64{6, 10, 12, 16, MaxListItems} {
			notTheTop(fmt.Sprintf("the list as %d items", count), count, 4, leaves[4:6], nodes)
		}
		refused("a list longer than any list", MaxListItems+1, 4, leaves[4:6], nodes)
		// Items outside the list, and none at all.
		refused("items beyond the end", 11, 10, leaves[4:6], nodes)
		refused("no items", 11, 4, nil, nodes)
		refused("items at a place no number reaches", 11, math.MaxUint64, leaves[4:6], nodes)
		// Cross-algorithm refusal.
		otherAlg := HashAlgSHA3_512
		if alg == HashAlgSHA3_512 {
			otherAlg = HashAlgSHA256
		}
		if _, err := checkBranch(otherAlg, fileTree, 11, 4, leaves[4:6], nodes); err == nil {
			t.Fatalf("%s: checkBranch accepted leaves of the other algorithm", alg)
		}
		badCarried := slices.Clone(nodes)
		badCarried[0].node.Hash = ZeroHash(otherAlg)
		refused("a carried node of the other algorithm", 11, 4, leaves[4:6], badCarried)
	}
}

func TestAListsTreeHasNoPlaceBeyondItsCount(t *testing.T) {
	// Trees that fill a level by repeating their last item let that item be
	// shown again at the place after it. Here the place is not there.
	for _, count := range []uint64{1, 3, 5, 7} {
		leaves := fileLeaves(HashAlgSHA256, int(count))
		tree := must[*listTree](t)(buildListTree(HashAlgSHA256, fileTree, leaves))
		nodes := must[[]carried](t)(tree.open(count-1, count))
		if _, err := checkBranch(HashAlgSHA256, fileTree, count, count, leaves[count-1:], nodes); err == nil {
			t.Fatalf("the last of %d items is shown again at the place after it", count)
		}
		if _, err := tree.open(count, count+1); err == nil {
			t.Fatalf("a list of %d opens at the place after its last", count)
		}
		if _, err := tree.open(count-1, count-1); err == nil {
			t.Fatalf("a list of %d opens with nothing opened", count)
		}
	}
}

func TestSizesThatDoNotFitAreAnError(t *testing.T) {
	leaves := fileLeaves(HashAlgSHA256, 2)
	leaves[0].node.Size = math.MaxUint64
	if _, err := topOf(HashAlgSHA256, fileTree, leaves); err == nil {
		t.Fatal("sizes that do not fit were added")
	}
	if _, err := buildListTree(HashAlgSHA256, fileTree, leaves); err == nil {
		t.Fatal("sizes that do not fit were added in a tree that is kept")
	}
	// The same for the bytes that come before an opened item.
	four := fileLeaves(HashAlgSHA256, 4)
	tree := must[*listTree](t)(buildListTree(HashAlgSHA256, fileTree, four))
	nodes := must[[]carried](t)(tree.open(3, 4))
	for at := range nodes {
		nodes[at].node.Size = math.MaxUint64
	}
	if _, err := checkBranch(HashAlgSHA256, fileTree, 4, 3, four[3:], nodes); err == nil {
		t.Fatal("sizes that do not fit were added in a branch")
	}
}

func TestANameInASortedFolderIsFoundAtItsOnePlaceOrShownMissing(t *testing.T) {
	type verdict struct{ answered, present bool }
	for _, alg := range bothAlgs {
		for count := 1; count <= 20; count++ {
			leaves := sortedFolder(alg, count)
			tree := must[*listTree](t)(buildListTree(alg, folderTree, leaves))
			top := must[Node](t)(tree.top())
			verdictAt := func(name string, index int) verdict {
				nodes := must[[]carried](t)(tree.open(uint64(index), uint64(index)+1))
				result, present, err := checkLookup(alg, uint64(count), uint64(index), leaves[index], name, nodes)
				if err != nil || result.top != top {
					return verdict{}
				}
				return verdict{true, present}
			}
			for place, entry := range leaves {
				for index := range count {
					// The name itself: there, at its own place and nowhere else.
					if got := verdictAt(entry.name, index); got != (verdict{index == place, index == place}) {
						t.Fatalf("%s %d entries: the name at %d, asked at %d: %+v", alg, count, place, index, got)
					}
					// A name just after it: missing, shown by the entry before
					// it, and by no other entry.
					if got := verdictAt(entry.name+"!", index); got != (verdict{index == place, false}) {
						t.Fatalf("%s %d entries: a name after %d, asked at %d: %+v", alg, count, place, index, got)
					}
				}
			}
			// A name before every entry: missing, shown by the first entry.
			for index := range count {
				if got := verdictAt("a", index); got != (verdict{index == 0, false}) {
					t.Fatalf("%s %d entries: a name before all, asked at %d: %+v", alg, count, index, got)
				}
			}
		}
	}
}

func TestAFolderBuiltOutOfOrderCannotShowOneNameAtTwoPlaces(t *testing.T) {
	// An author is free to hash any list. Whatever it hashed, a name has
	// one place, and an entry anywhere else cannot be shown at all.
	generator := numbers(0x5c10_71c5_eed5_eed5)
	alphabet := []string{"a", "b", "c", "d", "e", "f"}
	type answer struct {
		index   int
		present bool
	}
	shownAnywhere := 0
	for range 400 {
		count := 2 + generator.next(16)
		names := make([]string, count)
		for at := range names {
			names[at] = alphabet[generator.next(len(alphabet))]
		}
		leaves := folderLeaves(HashAlgSHA256, names...)
		tree := must[*listTree](t)(listTreeOf(HashAlgSHA256, folderTree, leaves))
		top := must[Node](t)(tree.top())
		for _, name := range alphabet {
			var answers []answer
			for index, entry := range leaves {
				nodes := must[[]carried](t)(tree.open(uint64(index), uint64(index)+1))
				result, present, err := checkLookup(HashAlgSHA256, uint64(count), uint64(index), entry, name, nodes)
				if err == nil && result.top == top {
					answers = append(answers, answer{index, present})
				}
				// An entry with this name that is shown as a plain branch
				// passes only at the place a search would reach.
				if entry.name == name {
					plain, err := checkBranch(HashAlgSHA256, folderTree, uint64(count), uint64(index), []leaf{entry}, nodes)
					opens := err == nil && plain.top == top
					foundHere := len(answers) > 0 && answers[len(answers)-1] == (answer{index, true})
					if opens != foundHere {
						t.Fatalf("%v: %s at %d opens: %v, and a search finds it there: %v", names, name, index, opens, foundHere)
					}
					if opens {
						shownAnywhere++
					}
				}
			}
			if len(answers) > 1 {
				t.Fatalf("%v: %s is answered at %+v", names, name, answers)
			}
		}
	}
	// The test would say nothing if no entry of these folders could ever be
	// shown.
	if shownAnywhere < 400 {
		t.Fatalf("only %d entries could be shown at all", shownAnywhere)
	}
}

func TestBranchesOfAFolderBuiltOutOfOrderOpenOnlyWhereASearchAgrees(t *testing.T) {
	// "c" sits left of a fork named "b": it cannot be shown, alone or in a
	// branch, and a search for it is sent to "b", which says it is missing.
	leaves := folderLeaves(HashAlgSHA256, "a", "c", "b", "d")
	tree := must[*listTree](t)(listTreeOf(HashAlgSHA256, folderTree, leaves))
	top := must[Node](t)(tree.top())
	opens := func(start, end int) bool {
		nodes := must[[]carried](t)(tree.open(uint64(start), uint64(end)))
		result, err := checkBranch(HashAlgSHA256, folderTree, 4, uint64(start), leaves[start:end], nodes)
		return err == nil && result.top == top
	}
	for _, branch := range []struct {
		what       string
		start, end int
		opens      bool
	}{
		{"a", 0, 1, true},
		{"c, alone", 1, 2, false},
		{"a and c", 0, 2, false},
		{"c and b", 1, 3, false},
		{"b", 2, 3, true},
		{"d", 3, 4, true},
		{"b and d", 2, 4, true},
		{"c, b and d", 1, 4, false},
		{"the whole list", 0, 4, false},
	} {
		if opens(branch.start, branch.end) != branch.opens {
			t.Fatalf("%s opens: %v", branch.what, !branch.opens)
		}
	}
	nodes := must[[]carried](t)(tree.open(2, 3))
	result, present, err := checkLookup(HashAlgSHA256, 4, 2, leaves[2], "c", nodes)
	if err != nil || result.top != top || present {
		t.Fatalf("a search for c at the place of b: present: %v (%v)", present, err)
	}
	// And at the place where c is, a search for c is not answered.
	nodes = must[[]carried](t)(tree.open(1, 2))
	if result, _, err := checkLookup(HashAlgSHA256, 4, 1, leaves[1], "c", nodes); err == nil && result.top == top {
		t.Fatal("a search for c is answered at a place it would not reach")
	}
}

func TestACarriedNameIsHeldToTheForkItEnters(t *testing.T) {
	// The first name under a carried right half is part of the fork above
	// it. Another name there gives another top.
	leaves := sortedFolder(HashAlgSHA256, 8)
	tree := must[*listTree](t)(buildListTree(HashAlgSHA256, folderTree, leaves))
	top := must[Node](t)(tree.top())
	nodes := must[[]carried](t)(tree.open(1, 2))
	if honest := must[shown](t)(checkBranch(HashAlgSHA256, folderTree, 8, 1, leaves[1:2], nodes)); honest.top != top {
		t.Fatal("the branch as it was made does not rebuild to the top")
	}
	last := len(nodes) - 1
	nodes[last].firstName = "name-9999"
	if forged, err := checkBranch(HashAlgSHA256, folderTree, 8, 1, leaves[1:2], nodes); err == nil && forged.top == top {
		t.Fatal("a carried node under another name rebuilds to the top")
	}
}

func TestAFilesTreeCarriesNoNames(t *testing.T) {
	leaves := fileLeaves(HashAlgSHA256, 4)
	tree := must[*listTree](t)(buildListTree(HashAlgSHA256, fileTree, leaves))
	nodes := must[[]carried](t)(tree.open(0, 1))
	for at := range nodes {
		if nodes[at].firstName != "" {
			t.Fatal("a file's tree gave a name")
		}
	}
	nodes[0].firstName = "x"
	if _, err := checkBranch(HashAlgSHA256, fileTree, 4, 0, leaves[:1], nodes); err == nil {
		t.Fatal("a node of a file's tree was taken with a name")
	}
}

func TestTheCarriedNodeThatBeginsAFoldersListHasNoName(t *testing.T) {
	// A fork hashes the first name of its right half. The node that begins
	// the list is in no right half, so nothing would cover a name for it:
	// it has none, and one that comes with a name is refused. Every other
	// carried node has the name its fork hashes, and no other.
	for count := 2; count <= 20; count++ {
		leaves := sortedFolder(HashAlgSHA256, count)
		tree := must[*listTree](t)(buildListTree(HashAlgSHA256, folderTree, leaves))
		top := must[Node](t)(tree.top())
		for start := 0; start < count; start++ {
			for end := start + 1; end <= count; end++ {
				nodes := must[[]carried](t)(tree.open(uint64(start), uint64(end)))
				rebuilds := func(nodes []carried) bool {
					result, err := checkBranch(HashAlgSHA256, folderTree, uint64(count), uint64(start), leaves[start:end], nodes)
					return err == nil && result.top == top
				}
				if !rebuilds(nodes) {
					t.Fatalf("%d entries, %d up to %d: the branch does not rebuild to the top", count, start, end)
				}
				for index := range nodes {
					what := fmt.Sprintf("%d entries, %d up to %d, carried node %d", count, start, end, index)
					beginsTheList := index == 0 && start > 0
					if (nodes[index].firstName == "") != beginsTheList {
						t.Fatalf("%s is carried under the name %q", what, nodes[index].firstName)
					}
					renamed := slices.Clone(nodes)
					renamed[index].firstName = "name-9999"
					if rebuilds(renamed) {
						t.Fatalf("%s rebuilds to the top under another name", what)
					}
					nameless := slices.Clone(nodes)
					nameless[index].firstName = ""
					if rebuilds(nameless) != beginsTheList {
						t.Fatalf("%s, with no name, rebuilds to the top: %v", what, !beginsTheList)
					}
				}
			}
		}
	}
}
