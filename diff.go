package scionic

import (
	"slices"
	"strings"
)

// What changed between two trees.
//
// Two trees are compared folder by folder. Where both have the same hash
// under a name, everything below it is the same, and nothing below it is
// read.

// ChangeKind is the kind of difference between an old tree and a new one.
type ChangeKind uint8

const (
	// ChangeAdded: the new tree has this entry, and the old one has nothing
	// there. A folder that was added is one change: what is in it is not
	// listed.
	ChangeAdded ChangeKind = iota + 1
	// ChangeRemoved: the old tree has this entry, and the new one has
	// nothing there.
	ChangeRemoved
	// ChangeChanged: both trees have an entry here, and it differs: a
	// file's bytes, or an entry's extra data. A folder is listed here only
	// for its extra data. What differs inside it is listed by its own path.
	ChangeChanged
)

func (k ChangeKind) String() string {
	switch k {
	case ChangeAdded:
		return "added"
	case ChangeRemoved:
		return "removed"
	case ChangeChanged:
		return "changed"
	}
	return "no change"
}

// Change is one difference between an old tree and a new one.
type Change struct {
	Kind ChangeKind
	// Path is where in the tree the change is: names with "/" between
	// them.
	Path string
	// Old is the old tree's entry: for ChangeRemoved and ChangeChanged.
	Old Entry
	// New is the new tree's entry: for ChangeAdded and ChangeChanged.
	New Entry
}

// DefaultMaxChanges is the most changes that Diff lists.
const DefaultMaxChanges = 1_000_000

// maxDiffBytes is the maximum approximate encoded bytes retained across
// returned changes (64 MiB) so a DAG repeating large-extra entries cannot
// exhaust memory within the change-count limit.
const maxDiffBytes uint64 = 64 << 20

// maxPairCacheBytes is the maximum approximate bytes retained in the
// memoized folder-pair diff cache.
const maxPairCacheBytes uint64 = 64 << 20

func tooMany(most, found int) error {
	return limitExceeded("the changes between two trees", uint64(max(most, 0)), uint64(found))
}

func tooManyBytes(bytes uint64) error {
	return limitExceeded("the bytes of changes between two trees", maxDiffBytes, bytes)
}

// localChange is one immediate difference inside a (oldFolder, newFolder)
// pair, cached so a repeated pair in a shared DAG is loaded, hashed, and
// merged at most once.
type localChange struct {
	kind ChangeKind
	old  Entry
	new  Entry
}

func (c localChange) entryBytes() uint64 {
	switch c.kind {
	case ChangeAdded:
		return uint64(c.new.EncodedLen())
	case ChangeRemoved:
		return uint64(c.old.EncodedLen())
	case ChangeChanged:
		return uint64(c.old.EncodedLen()) + uint64(c.new.EncodedLen())
	}
	return 0
}

func (c localChange) name() string {
	if c.kind == ChangeAdded {
		return c.new.Name()
	}
	return c.old.Name()
}

type childPair struct {
	name     string
	oldChild Target
	newChild Target
}

type pairDiff struct {
	local       []localChange
	subfolders  []childPair
	approxBytes uint64
}

func diffFolderPair(store Store, oldFolder, newFolder Target) (*pairDiff, error) {
	oldList, err := FolderOf(store, oldFolder)
	if err != nil {
		return nil, err
	}
	newList, err := FolderOf(store, newFolder)
	if err != nil {
		return nil, err
	}
	olds, news := oldList.Entries(), newList.Entries()
	left, right := 0, 0
	var local []localChange
	var subfolders []childPair
	var approxBytes uint64
	for left < len(olds) || right < len(news) {
		order := 0
		switch {
		case right == len(news):
			order = -1
		case left == len(olds):
			order = 1
		default:
			order = strings.Compare(olds[left].Name(), news[right].Name())
		}
		switch {
		case order < 0:
			entry := olds[left]
			approxBytes = addSaturating(approxBytes, uint64(entry.EncodedLen()))
			local = append(local, localChange{kind: ChangeRemoved, old: entry})
			left++
		case order > 0:
			entry := news[right]
			approxBytes = addSaturating(approxBytes, uint64(entry.EncodedLen()))
			local = append(local, localChange{kind: ChangeAdded, new: entry})
			right++
		default:
			older, newer := olds[left], news[right]
			switch {
			case older.Kind() != newer.Kind():
				approxBytes = addSaturating(approxBytes, uint64(older.EncodedLen())+uint64(newer.EncodedLen()))
				local = append(local,
					localChange{kind: ChangeRemoved, old: older},
					localChange{kind: ChangeAdded, new: newer})
			case older.Kind() == KindFile:
				if !older.Equal(newer) {
					approxBytes = addSaturating(approxBytes, uint64(older.EncodedLen())+uint64(newer.EncodedLen()))
					local = append(local, localChange{kind: ChangeChanged, old: older, new: newer})
				}
			default:
				if older.Target() != newer.Target() {
					approxBytes = addSaturating(approxBytes, uint64(len(older.Name()))+160)
					subfolders = append(subfolders, childPair{name: older.Name(), oldChild: older.Target(), newChild: newer.Target()})
				}
				if !older.Extra().Equal(newer.Extra()) {
					approxBytes = addSaturating(approxBytes, uint64(older.EncodedLen())+uint64(newer.EncodedLen()))
					local = append(local, localChange{kind: ChangeChanged, old: older, new: newer})
				}
			}
			left++
			right++
		}
	}
	return &pairDiff{
		local:       local,
		subfolders:  subfolders,
		approxBytes: approxBytes,
	}, nil
}

// Diff gives the differences between two trees that a store holds, sorted
// by path. Both trees must have a folder on top, or be the same tree.
//
// A change is listed at every place it has. A tree keeps a folder once,
// however many places the folder has in it, so two small trees can differ
// at more places than any list holds. More than DefaultMaxChanges changes
// (or more than 64 MiB of change data) are an error, found as soon as the
// limit is crossed.
func Diff(store Store, old, new Root) ([]Change, error) {
	return DiffWithin(store, old, new, DefaultMaxChanges)
}

// DiffWithin gives the differences between two trees, as Diff gives them,
// where more than most changes (or more than 64 MiB of change data) are an
// error.
func DiffWithin(store Store, old, new Root, most int) ([]Change, error) {
	changes, err := findChanges(store, old, new, most)
	if err != nil {
		return nil, err
	}
	if len(changes) > most {
		return nil, tooMany(most, len(changes))
	}
	return changes, nil
}

// findChanges gives the differences, sorted by path. Stops as soon as more
// than most changes or more than maxDiffBytes of change data are accumulated,
// and memoizes unique (oldFolder, newFolder) pairs so repeated subtrees are
// decoded once.
func findChanges(store Store, old, new Root, most int) ([]Change, error) {
	if !old.Alg().Valid() || !new.Alg().Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	if old.Alg() != new.Alg() {
		return nil, invalid("trees built with different hash algorithms cannot be compared")
	}
	oldRecord, err := RecordOf(store, old)
	if err != nil {
		return nil, err
	}
	newRecord, err := RecordOf(store, new)
	if err != nil {
		return nil, err
	}
	if oldRecord.Top() == newRecord.Top() {
		return nil, nil
	}
	if oldRecord.Top().Kind != KindFolder || newRecord.Top().Kind != KindFolder {
		return nil, invalid("a tree with a file on top has no entries to compare")
	}
	type pairKey struct {
		old, new Target
	}
	// The pairs on the way down to the one that is compared, each with how
	// many of its subfolders were entered and how long the path to it is. Only
	// one path is held, however many subfolders are still to come.
	type onTheWay struct {
		pair    *pairDiff
		entered int
		length  int
	}
	var changes []Change
	var changeBytes uint64
	pairCache := make(map[pairKey]*pairDiff)
	var pairCacheBytes uint64
	var way []onTheWay
	var path []byte
	next, more := pairKey{old: oldRecord.Top(), new: newRecord.Top()}, true
	for more || len(way) > 0 {
		if more {
			more = false
			if len(changes) > most {
				return nil, tooMany(most, len(changes))
			}
			if len(way) >= MaxFolderDepth {
				return nil, &Error{kind: kindTooDeep, Limit: MaxFolderDepth}
			}
			computed, cached := pairCache[next]
			if !cached {
				computed, err = diffFolderPair(store, next.old, next.new)
				if err != nil {
					return nil, err
				}
				if bytes := max(computed.approxBytes, 128); bytes <= maxPairCacheBytes {
					if pairCacheBytes+bytes > maxPairCacheBytes {
						// Full: what was kept makes room, so that a pair that
						// comes again from here on is read once more, not each
						// time.
						clear(pairCache)
						pairCacheBytes = 0
					}
					pairCacheBytes += bytes
					pairCache[next] = computed
				}
			}
			for _, item := range computed.local {
				path := string(path) + item.name()
				changeBytes = addSaturating(addSaturating(changeBytes, uint64(len(path))), item.entryBytes())
				if changeBytes > maxDiffBytes {
					return nil, tooManyBytes(changeBytes)
				}
				changes = append(changes, Change{Kind: item.kind, Path: path, Old: item.old, New: item.new})
				if len(changes) > most {
					return nil, tooMany(most, len(changes))
				}
			}
			way = append(way, onTheWay{pair: computed, length: len(path)})
		}
		last := &way[len(way)-1]
		path = path[:last.length]
		if last.entered == len(last.pair.subfolders) {
			last.pair = nil
			way = way[:len(way)-1]
			continue
		}
		child := last.pair.subfolders[last.entered]
		last.entered++
		path = append(append(path, child.name...), '/')
		next, more = pairKey{old: child.oldChild, new: child.newChild}, true
	}
	slices.SortStableFunc(changes, func(left, right Change) int { return strings.Compare(left.Path, right.Path) })
	return changes, nil
}
