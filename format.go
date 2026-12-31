package scionic

import (
	"encoding"
	"encoding/binary"
	"encoding/json"
	"iter"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The things a tree is made of, and their exact bytes.
//
//   - A chunk is a range of a file's bytes. Its hash is the hash of those
//     bytes under the tree's hash algorithm, and nothing else.
//   - A file is the list of its chunks, in the file's order.
//   - A folder is the list of its entries, sorted by name. An entry holds a
//     name, and the file or folder under it.
//   - The record says what a tree's root stands for.
//
// A thing's hash covers what the thing is, and its parent's hash covers where
// it sits. So a file has no name of its own and a chunk has no number of its
// own: the name is in the folder, and the number is the chunk's place in the
// file's list.
//
// A value of one of these types is always well formed. It is checked when it
// is made and when it is read from bytes, and reading is strict: bytes that
// could be written in two ways are read in one way only.

const (
	// MaxChunkBytes is the most bytes a chunk may hold: 8 MiB.
	MaxChunkBytes = FastCDCMaxSize
	// MaxListItemBytes is the most bytes one item of a file's list takes across
	// supported hash algorithms: a 64-byte hash and a 4-byte length.
	MaxListItemBytes = MaxDigestBytes + 4
	// MaxNameBytes is the most bytes a name may hold.
	MaxNameBytes = 255
	// MaxExtraValues is the most values a set of extra data may hold.
	MaxExtraValues = 32
	// MaxExtraNameBytes is the most bytes the name of an extra value may
	// hold.
	MaxExtraNameBytes = 64
	// MaxExtraValueBytes is the most bytes an extra value may hold.
	MaxExtraValueBytes = 1024
	// MaxFolderDepth is the most folders that may sit inside one another,
	// the top one counted.
	MaxFolderDepth = 128
	// MaxCarriedNodes is the most nodes a branch may carry: 40 on each
	// side of what it shows.
	MaxCarriedNodes = 80
	// MaxExtraBytes is the most bytes a set of extra data may take: how
	// many values it has, and 32 values that are as long as they can be.
	MaxExtraBytes = 2 + MaxExtraValues*(4+MaxExtraNameBytes+MaxExtraValueBytes)
	// MaxRecordBytes is the most bytes a record may take across supported hash
	// algorithms: its fixed part (for SHA3-512), and extra data that is as full
	// as it can be.
	MaxRecordBytes = 35 + MaxDigestBytes + MaxExtraBytes
	// MaxEntryBytes is the most bytes a folder's entry may take across supported
	// hash algorithms: its fixed part (for SHA3-512), the longest name, and
	// extra data that is as full as it can be.
	MaxEntryBytes = 11 + MaxDigestBytes + MaxNameBytes + MaxExtraBytes
	// ChunkingKey names the extra value of a record that says how the tree's
	// files were chunked.
	ChunkingKey = "chunking"
	// TimestampKey names the extra value of a record that says when the
	// tree was built.
	TimestampKey = "timestamp"
	// ReservedExtraPrefix is the extra-data key prefix reserved for future
	// specification keys. Builders refuse keys with this prefix; readers
	// preserve them when decoding.
	ReservedExtraPrefix = "scionic."
	// ChunkingFastCDCV1 is how a tree says that its files were chunked by
	// content with the standard default profile (512 KiB min, 2 MiB target,
	// 8 MiB max).
	ChunkingFastCDCV1 = "fastcdc-v1"
	// ChunkingFastCDC256kV1 is how a tree says that its files were chunked
	// with the smaller backup profile for poor or constrained connections
	// (64 KiB min, 256 KiB target, 2 MiB max).
	ChunkingFastCDC256kV1 = "fastcdc-256k-v1"

	chunkingFixedPrefix = "fixed-"

	fileLeafMark   = 0x00
	folderLeafMark = 0x02
	fileMark       = 0x10
	folderMark     = 0x11
	recordMark     = 0x20
)

// reader reads numbers and bytes off the front of a slice. Once a
// read fails, err is set, and every later read gives zero values: a caller
// looks at err before it trusts what it read.
type reader struct {
	bytes []byte
	what  string
	err   error
}

func (r *reader) take(count int) []byte {
	if r.err != nil {
		return nil
	}
	if count < 0 || len(r.bytes) < count {
		r.err = invalid(r.what + " is cut short")
		return nil
	}
	head := r.bytes[:count:count]
	r.bytes = r.bytes[count:]
	return head
}

func (r *reader) u8() uint8 {
	if taken := r.take(1); len(taken) == 1 {
		return taken[0]
	}
	return 0
}

func (r *reader) u16() uint16 {
	if taken := r.take(2); len(taken) == 2 {
		return binary.BigEndian.Uint16(taken)
	}
	return 0
}

func (r *reader) u32() uint32 {
	if taken := r.take(4); len(taken) == 4 {
		return binary.BigEndian.Uint32(taken)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if taken := r.take(8); len(taken) == 8 {
		return binary.BigEndian.Uint64(taken)
	}
	return 0
}

func (r *reader) alg() HashAlg {
	code := r.u8()
	if r.err != nil {
		return 0
	}
	alg, ok := HashAlgFromCode(code)
	if !ok {
		r.err = invalid("an unknown hash algorithm")
		return 0
	}
	return alg
}

func (r *reader) hash(alg HashAlg) Hash {
	if !alg.Valid() {
		if r.err == nil {
			r.err = invalid("an unknown hash algorithm")
		}
		return Hash{}
	}
	n := alg.DigestLen()
	taken := r.take(n)
	if len(taken) != n {
		return Hash{}
	}
	hash := Hash{alg: alg}
	copy(hash.bytes[:n], taken)
	return hash
}

func (r *reader) taggedHash() Hash {
	alg := r.alg()
	if r.err != nil {
		return Hash{}
	}
	return r.hash(alg)
}

func (r *reader) remaining() int {
	return len(r.bytes)
}

func (r *reader) isEmpty() bool {
	return len(r.bytes) == 0
}

// finish: everything must have been read.
func (r *reader) finish() error {
	if r.err != nil {
		return r.err
	}
	if len(r.bytes) != 0 {
		return invalid(r.what + " has bytes after its end")
	}
	return nil
}

// Kind says whether an entry is a file or a folder.
type Kind uint8

const (
	// KindFile is a file: a list of chunks.
	KindFile Kind = 1
	// KindFolder is a folder: a list of entries.
	KindFolder Kind = 2
)

func (k Kind) String() string {
	switch k {
	case KindFile:
		return "file"
	case KindFolder:
		return "folder"
	}
	return "neither a file nor a folder"
}

func kindFromByte(value byte) (Kind, error) {
	if kind := Kind(value); kind == KindFile || kind == KindFolder {
		return kind, nil
	}
	return 0, invalid("an entry is neither a file nor a folder")
}

// Target is a file or a folder as the thing above it names it: its kind,
// its hash, and how many bytes of file content it holds.
type Target struct {
	Kind Kind
	Hash Hash
	Size uint64
}

// Alg is the hash algorithm used by this target.
func (t Target) Alg() HashAlg {
	return t.Hash.Alg()
}

func (t Target) require(kind Kind) error {
	if t.Kind == kind {
		return nil
	}
	if kind == KindFile {
		return invalid("a folder was given where a file is needed")
	}
	return invalid("a file was given where a folder is needed")
}

func (t Target) requireAlg(alg HashAlg) error {
	if !alg.Valid() {
		return invalid("an unknown hash algorithm")
	}
	if t.Hash.Alg() != alg {
		return invalid("a target uses another hash algorithm")
	}
	return nil
}

// CheckName checks a name: 1 to 255 bytes of UTF-8, no "/", no zero byte,
// and not "." or "..".
func CheckName(name string) error {
	var reason string
	switch {
	case name == "":
		reason = "it is empty"
	case len(name) > MaxNameBytes:
		reason = "it is longer than 255 bytes"
	case name == "." || name == "..":
		reason = "it is a dot name"
	case strings.IndexByte(name, '/') >= 0:
		reason = "it holds a slash"
	case strings.IndexByte(name, 0) >= 0:
		reason = "it holds a zero byte"
	case !utf8.ValidString(name):
		reason = "it is not UTF-8"
	default:
		return nil
	}
	return &Error{kind: kindInvalidName, Name: first80(name), Reason: reason}
}

// ExtraData is a small set of named values, kept beside a name in a folder
// or in a tree's record. It holds at most 32 values. A value's name is 1 to
// 64 bytes of UTF-8, and a value is at most 1,024 bytes.
//
// A set is never changed once it is made: With and Without give another set.
// The zero value is the empty set.
type ExtraData struct {
	// pairs are in the order of their names' bytes, with no name twice.
	pairs []extraPair
}

// A value is kept as a string, which cannot be changed, whatever its bytes
// are.
type extraPair struct {
	name  string
	value string
}

func (e ExtraData) find(name string) (int, bool) {
	at := sort.Search(len(e.pairs), func(index int) bool { return e.pairs[index].name >= name })
	return at, at < len(e.pairs) && e.pairs[at].name == name
}

// With gives the same set with one more value, in place of any value of the
// same name.
func (e ExtraData) With(name string, value []byte) (ExtraData, error) {
	return e.with(name, string(value))
}

// WithText is With for a value that is text.
func (e ExtraData) WithText(name, value string) (ExtraData, error) {
	return e.with(name, value)
}

func (e ExtraData) with(name, value string) (ExtraData, error) {
	if name == "" || len(name) > MaxExtraNameBytes {
		return ExtraData{}, invalid("the name of an extra value is not 1 to 64 bytes")
	}
	if strings.HasPrefix(name, ReservedExtraPrefix) {
		return ExtraData{}, invalid(`extra data names starting with "scionic." are reserved`)
	}
	if !utf8.ValidString(name) {
		return ExtraData{}, invalid("the name of an extra value is not UTF-8")
	}
	if len(value) > MaxExtraValueBytes {
		return ExtraData{}, invalid("an extra value is longer than 1,024 bytes")
	}
	at, found := e.find(name)
	if !found && len(e.pairs) >= MaxExtraValues {
		return ExtraData{}, invalid("extra data holds more than 32 values")
	}
	pairs := make([]extraPair, 0, len(e.pairs)+1)
	pairs = append(pairs, e.pairs[:at]...)
	pairs = append(pairs, extraPair{name, value})
	if found {
		at++
	}
	pairs = append(pairs, e.pairs[at:]...)
	return ExtraData{pairs}, nil
}

// Without gives the same set without the value of this name.
func (e ExtraData) Without(name string) ExtraData {
	at, found := e.find(name)
	if !found {
		return e
	}
	pairs := make([]extraPair, 0, len(e.pairs)-1)
	pairs = append(pairs, e.pairs[:at]...)
	pairs = append(pairs, e.pairs[at+1:]...)
	return ExtraData{pairs}
}

// checkNoReserved rejects any reserved "scionic." key. Used when assembling
// new entries and records so decoded metadata carrying future "scionic." keys
// cannot be silently written into newly built trees.
func (e ExtraData) checkNoReserved() error {
	for _, pair := range e.pairs {
		if strings.HasPrefix(pair.name, ReservedExtraPrefix) {
			return invalid(`extra data names starting with "scionic." are reserved`)
		}
	}
	return nil
}

// Get gives a copy of the value of this name.
func (e ExtraData) Get(name string) ([]byte, bool) {
	at, found := e.find(name)
	if !found {
		return nil, false
	}
	return []byte(e.pairs[at].value), true
}

// Text gives a value as text, when it is UTF-8.
func (e ExtraData) Text(name string) (string, bool) {
	at, found := e.find(name)
	if !found || !utf8.ValidString(e.pairs[at].value) {
		return "", false
	}
	return e.pairs[at].value, true
}

// raw gives a value's bytes as a string, whatever they are.
func (e ExtraData) raw(name string) (string, bool) {
	at, found := e.find(name)
	if !found {
		return "", false
	}
	return e.pairs[at].value, true
}

// Len is how many values the set holds.
func (e ExtraData) Len() int {
	return len(e.pairs)
}

// All gives the values, in the order of their names' bytes. Each value is a
// copy.
func (e ExtraData) All() iter.Seq2[string, []byte] {
	return func(yield func(string, []byte) bool) {
		for _, pair := range e.pairs {
			if !yield(pair.name, []byte(pair.value)) {
				return
			}
		}
	}
}

// Equal reports whether two sets hold the same values under the same names.
func (e ExtraData) Equal(other ExtraData) bool {
	if len(e.pairs) != len(other.pairs) {
		return false
	}
	for at := range e.pairs {
		if e.pairs[at] != other.pairs[at] {
			return false
		}
	}
	return true
}

func (e ExtraData) encodedLen() int {
	length := 2
	for _, pair := range e.pairs {
		length += 4 + len(pair.name) + len(pair.value)
	}
	return length
}

// estimatedBytes is an approximate in-memory footprint including slice and
// string overhead.
func (e ExtraData) estimatedBytes() uint64 {
	return addSaturating(uint64(len(e.pairs))*128, uint64(e.encodedLen()))
}

// MarshalJSON refuses JSON marshaling so private fields are never silently
// written as "{}".
func (e ExtraData) MarshalJSON() ([]byte, error) {
	return nil, invalid("scionic.ExtraData does not support JSON marshaling; use the binary format")
}

// UnmarshalJSON refuses JSON unmarshaling so private fields are never silently
// left empty.
func (e *ExtraData) UnmarshalJSON([]byte) error {
	return invalid("scionic.ExtraData does not support JSON unmarshaling; use the binary format")
}

func (e ExtraData) appendTo(out []byte) []byte {
	out = binary.BigEndian.AppendUint16(out, uint16(len(e.pairs)))
	for _, pair := range e.pairs {
		out = binary.BigEndian.AppendUint16(out, uint16(len(pair.name)))
		out = append(out, pair.name...)
		out = binary.BigEndian.AppendUint16(out, uint16(len(pair.value)))
		out = append(out, pair.value...)
	}
	return out
}

func decodeExtraData(r *reader) (ExtraData, error) {
	count := int(r.u16())
	if r.err != nil {
		return ExtraData{}, r.err
	}
	if count > MaxExtraValues {
		return ExtraData{}, invalid("extra data holds more than 32 values")
	}
	if count == 0 {
		return ExtraData{}, nil
	}
	pairs := make([]extraPair, 0, count)
	for index := 0; index < count; index++ {
		nameLen := int(r.u16())
		if r.err != nil {
			return ExtraData{}, r.err
		}
		if nameLen == 0 || nameLen > MaxExtraNameBytes {
			return ExtraData{}, invalid("the name of an extra value is not 1 to 64 bytes")
		}
		name := r.take(nameLen)
		if r.err != nil {
			return ExtraData{}, r.err
		}
		if index > 0 && pairs[index-1].name >= string(name) {
			return ExtraData{}, invalid("extra values are not in the order of their names, or a name is there twice")
		}
		if !utf8.Valid(name) {
			return ExtraData{}, invalid("the name of an extra value is not UTF-8")
		}
		valueLen := int(r.u16())
		if r.err != nil {
			return ExtraData{}, r.err
		}
		if valueLen > MaxExtraValueBytes {
			return ExtraData{}, invalid("an extra value is longer than 1,024 bytes")
		}
		value := r.take(valueLen)
		if r.err != nil {
			return ExtraData{}, r.err
		}
		pairs = append(pairs, extraPair{string(name), string(value)})
	}
	return ExtraData{pairs}, nil
}

// ChunkRef is one item of a file's list: a chunk's hash, and how many bytes
// it holds.
type ChunkRef struct {
	Hash   Hash
	Length uint32
}

// ChunkRefOf is the item for a chunk with these bytes, hashed with alg.
// A chunk holds 1 byte to 8 MiB.
func ChunkRefOf(alg HashAlg, bytes []byte) (ChunkRef, error) {
	if !alg.Valid() {
		return ChunkRef{}, invalid("an unknown hash algorithm")
	}
	if len(bytes) == 0 || len(bytes) > MaxChunkBytes {
		return ChunkRef{}, invalid("a chunk does not hold 1 byte to 8 MiB")
	}
	return ChunkRef{Hash: HashOf(alg, bytes), Length: uint32(len(bytes))}, nil
}

// Alg is the hash algorithm of this chunk item.
func (p ChunkRef) Alg() HashAlg {
	return p.Hash.Alg()
}

func (p ChunkRef) check() error {
	if !p.Hash.Alg().Valid() {
		return invalid("an unknown hash algorithm")
	}
	if p.Length == 0 || p.Length > MaxChunkBytes {
		return invalid("a chunk does not hold 1 byte to 8 MiB")
	}
	return nil
}

// Matches reports whether bytes are the chunk this item names: of its
// length, and with its hash.
func (p ChunkRef) Matches(bytes []byte) bool {
	return p.Hash.Alg().Valid() && uint64(len(bytes)) == uint64(p.Length) && HashOf(p.Hash.Alg(), bytes) == p.Hash
}

func (p ChunkRef) appendTo(out []byte) []byte {
	out = append(out, p.Hash.rawBytes()...)
	return binary.BigEndian.AppendUint32(out, p.Length)
}

func decodeChunkRef(r *reader, alg HashAlg) (ChunkRef, error) {
	item := ChunkRef{Hash: r.hash(alg), Length: r.u32()}
	if r.err != nil {
		return ChunkRef{}, r.err
	}
	if err := item.check(); err != nil {
		return ChunkRef{}, err
	}
	return item, nil
}

// Leaf is the item's leaf in its file's tree.
func (p ChunkRef) Leaf() Node {
	alg := p.Hash.Alg()
	d := alg.DigestLen()
	var message [1 + MaxListItemBytes]byte
	message[0] = fileLeafMark
	copy(message[1:1+d], p.Hash.rawBytes())
	binary.BigEndian.PutUint32(message[1+d:5+d], p.Length)
	return Node{Hash: HashOf(alg, message[:5+d]), Size: uint64(p.Length)}
}

// Entry is one entry of a folder: a name, the file or folder under it, and
// extra data. An entry is made by NewEntry, or read from a folder's list:
// the zero value is not an entry.
type Entry struct {
	name   string
	target Target
	extra  ExtraData
}

// NewEntry makes an entry. The name is checked as CheckName checks it.
func NewEntry(name string, target Target, extra ExtraData) (Entry, error) {
	if err := CheckName(name); err != nil {
		return Entry{}, err
	}
	if _, err := kindFromByte(byte(target.Kind)); err != nil {
		return Entry{}, err
	}
	if !target.Alg().Valid() {
		return Entry{}, invalid("an unknown hash algorithm")
	}
	if err := extra.checkNoReserved(); err != nil {
		return Entry{}, err
	}
	return Entry{name: name, target: target, extra: extra}, nil
}

// Name is the entry's name.
func (e Entry) Name() string {
	return e.name
}

// Kind says whether a file or a folder is under the entry.
func (e Entry) Kind() Kind {
	return e.target.Kind
}

// Size is how many bytes of file content are under the entry.
func (e Entry) Size() uint64 {
	return e.target.Size
}

// Hash is the hash of the file or folder under the entry.
func (e Entry) Hash() Hash {
	return e.target.Hash
}

// Alg is the hash algorithm of the target under this entry.
func (e Entry) Alg() HashAlg {
	return e.target.Hash.Alg()
}

// Target is the file or folder under the entry.
func (e Entry) Target() Target {
	return e.target
}

// Extra is the entry's extra data.
func (e Entry) Extra() ExtraData {
	return e.extra
}

// EncodedLen is how many bytes the entry takes in its folder's list.
func (e Entry) EncodedLen() int {
	return 1 + 8 + e.target.Hash.DigestLen() + 2 + len(e.name) + e.extra.encodedLen()
}

// Equal reports whether two entries are the same in everything.
func (e Entry) Equal(other Entry) bool {
	return e.name == other.name && e.target == other.target && e.extra.Equal(other.extra)
}

// MarshalJSON refuses JSON marshaling so private fields are never silently
// written as "{}".
func (e Entry) MarshalJSON() ([]byte, error) {
	return nil, invalid("scionic.Entry does not support JSON marshaling; use the binary format")
}

// UnmarshalJSON refuses JSON unmarshaling so private fields are never silently
// left empty.
func (e *Entry) UnmarshalJSON([]byte) error {
	return invalid("scionic.Entry does not support JSON unmarshaling; use the binary format")
}

func (e Entry) appendTo(out []byte) []byte {
	out = append(out, byte(e.target.Kind))
	out = binary.BigEndian.AppendUint64(out, e.target.Size)
	out = append(out, e.target.Hash.rawBytes()...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(e.name)))
	out = append(out, e.name...)
	return e.extra.appendTo(out)
}

func decodeEntry(r *reader, alg HashAlg) (Entry, error) {
	kindByte := r.u8()
	if r.err != nil {
		return Entry{}, r.err
	}
	kind, err := kindFromByte(kindByte)
	if err != nil {
		return Entry{}, err
	}
	size := r.u64()
	hash := r.hash(alg)
	nameLen := int(r.u16())
	nameBytes := r.take(nameLen)
	if r.err != nil {
		return Entry{}, r.err
	}
	if !utf8.Valid(nameBytes) {
		return Entry{}, invalid("a name is not UTF-8")
	}
	name := string(nameBytes)
	if err := CheckName(name); err != nil {
		return Entry{}, err
	}
	extra, err := decodeExtraData(r)
	if err != nil {
		return Entry{}, err
	}
	return Entry{name: name, target: Target{Kind: kind, Hash: hash, Size: size}, extra: extra}, nil
}

// Leaf is the entry's leaf in its folder's tree.
func (e Entry) Leaf() Node {
	node, _ := e.leafWith(nil)
	return node
}

// leafWith is the entry's leaf in its folder's tree. It writes the entry
// into room, and gives room back for the next entry.
func (e Entry) leafWith(room []byte) (Node, []byte) {
	room = append(room[:0], folderLeafMark)
	room = e.appendTo(room)
	return Node{Hash: HashOf(e.target.Hash.Alg(), room), Size: e.target.Size}, room
}

// leavesOf gives the leaves of a folder's entries, with their names.
func leavesOf(entries []Entry) []leaf {
	leaves := make([]leaf, len(entries))
	var room []byte
	for at := range entries {
		leaves[at].node, room = entries[at].leafWith(room)
		leaves[at].name = entries[at].name
	}
	return leaves
}

// leavesOfItems gives the leaves of a file's items. They have no names.
func leavesOfItems(items []ChunkRef) []leaf {
	leaves := make([]leaf, len(items))
	for at := range items {
		leaves[at].node = items[at].Leaf()
	}
	return leaves
}

func ownerHash(mark byte, count, size uint64, list Hash) Hash {
	alg := list.Alg()
	d := alg.DigestLen()
	var message [17 + MaxDigestBytes]byte
	message[0] = mark
	binary.BigEndian.PutUint64(message[1:9], count)
	binary.BigEndian.PutUint64(message[9:17], size)
	copy(message[17:17+d], list.rawBytes())
	return HashOf(alg, message[:17+d])
}

// FileHash is the hash of a file with count chunks and size bytes, whose
// list's tree has list on top.
func FileHash(count, size uint64, list Hash) Hash {
	return ownerHash(fileMark, count, size, list)
}

// FolderHash is the hash of a folder with count entries and size bytes of
// file content, whose list's tree has list on top.
func FolderHash(count, size uint64, list Hash) Hash {
	return ownerHash(folderMark, count, size, list)
}

// confirm holds a rebuilt top against the file or folder it should be the
// top of.
func confirm(target Target, count uint64, top Node) error {
	if err := target.requireAlg(top.Hash.Alg()); err != nil {
		return err
	}
	what := "a file's list"
	hash := FileHash(count, top.Size, top.Hash)
	if target.Kind == KindFolder {
		what = "a folder's list"
		hash = FolderHash(count, top.Size, top.Hash)
	}
	if top.Size != target.Size {
		return sizeMismatch(what, target.Size, top.Size)
	}
	if hash != target.Hash {
		return hashMismatch(what)
	}
	return nil
}

type chunkingKind uint8

const (
	chunkingFastCDCV1 chunkingKind = iota
	chunkingFastCDC256kV1
	chunkingFixed
)

// Chunking is how a tree's files are split into chunks. The zero value is
// [FastCDCV1] (standard default: 512 KiB min, 2 MiB target, 8 MiB max).
//
// Use [FastCDCV1] by default for maximum chunk deduplication across the
// network. [FastCDC256kV1] (64 KiB min, 256 KiB target, 2 MiB max) is strictly
// a backup profile for poor or constrained connections where 8 MiB chunks risk
// delay or timeout — just as [HashAlgSHA3_512] is a post-quantum backup to
// default [HashAlgSHA256].
type Chunking struct {
	kind  chunkingKind
	fixed uint32
}

// FastCDCV1 is the standard default content-defined chunking profile
// ("fastcdc-v1"): chunks of more than 512 KiB, about 2 MiB on average, and
// 8 MiB at most. Only a file's last chunk may be smaller. Use this by default
// for maximum deduplication across the network.
var FastCDCV1 = Chunking{}

// FastCDC256kV1 is the backup content-defined chunking profile for poor or
// constrained connections ("fastcdc-256k-v1"): chunks of more than 64 KiB,
// about 256 KiB on average, and 2 MiB at most. Only a file's last chunk may
// be smaller.
//
// Prefer [FastCDCV1] unless smaller chunks are explicitly needed for
// poor-bandwidth transport: trees built with this profile usually cut
// multi-chunk files differently from fastcdc-v1, reducing chunk
// deduplication across the network (single-chunk files up to 64 KiB and
// identical tail chunks still share chunk hashes under the same hash
// algorithm).
var FastCDC256kV1 = Chunking{kind: chunkingFastCDC256kV1}

// FastCDCV1Chunking returns the standard default fastcdc-v1 chunking mode.
func FastCDCV1Chunking() Chunking {
	return Chunking{}
}

// FastCDC256kV1Chunking returns the backup fastcdc-256k-v1 chunking mode for
// poor or constrained connections.
func FastCDC256kV1Chunking() Chunking {
	return Chunking{kind: chunkingFastCDC256kV1}
}

// FixedChunking chunks at a fixed size, of 1 byte to 8 MiB: every chunk but a
// file's last holds exactly this many bytes. It is for tests.
func FixedChunking(size uint32) (Chunking, error) {
	if size == 0 || size > MaxChunkBytes {
		return Chunking{}, invalid("a fixed chunk size is not 1 byte to 8 MiB")
	}
	return Chunking{kind: chunkingFixed, fixed: size}, nil
}

func (c Chunking) check() error {
	switch c.kind {
	case chunkingFastCDCV1, chunkingFastCDC256kV1:
		if c.fixed != 0 {
			return invalid("a fixed chunk size is not 1 byte to 8 MiB")
		}
		return nil
	case chunkingFixed:
		if c.fixed == 0 || c.fixed > MaxChunkBytes {
			return invalid("a fixed chunk size is not 1 byte to 8 MiB")
		}
		return nil
	default:
		return invalid("a record names a way of chunking that is not known")
	}
}

// IsContentDefined reports whether c is one of the production content-defined
// profiles (fastcdc-v1 or fastcdc-256k-v1).
func (c Chunking) IsContentDefined() bool {
	return (c.kind == chunkingFastCDCV1 || c.kind == chunkingFastCDC256kV1) && c.fixed == 0
}

// MaxChunkBytes is the maximum chunk byte length allowed by this chunking mode
// (8 MiB for fastcdc-v1, 2 MiB for fastcdc-256k-v1, or the fixed size). An
// invalid chunking returns 0.
func (c Chunking) MaxChunkBytes() int {
	if c.check() != nil {
		return 0
	}
	switch c.kind {
	case chunkingFastCDCV1:
		return FastCDCMaxSize
	case chunkingFastCDC256kV1:
		return FastCDC256kMaxSize
	case chunkingFixed:
		return int(c.fixed)
	default:
		return 0
	}
}

// Fixed gives the size of a chunk when every chunk has one size.
func (c Chunking) Fixed() (size uint32, fixed bool) {
	if c.kind == chunkingFixed && c.fixed != 0 {
		return c.fixed, true
	}
	return 0, false
}

// Tag is how a record says this: "fastcdc-v1", "fastcdc-256k-v1", or "fixed-"
// and the size.
func (c Chunking) Tag() string {
	switch c.kind {
	case chunkingFastCDCV1:
		return ChunkingFastCDCV1
	case chunkingFastCDC256kV1:
		return ChunkingFastCDC256kV1
	case chunkingFixed:
		return chunkingFixedPrefix + strconv.FormatUint(uint64(c.fixed), 10)
	default:
		return ""
	}
}

func (c Chunking) String() string {
	return c.Tag()
}

// MarshalText writes the canonical chunking tag ("fastcdc-v1",
// "fastcdc-256k-v1", or "fixed-<n>").
func (c Chunking) MarshalText() ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	return []byte(c.Tag()), nil
}

// UnmarshalText reads a canonical chunking tag ("fastcdc-v1",
// "fastcdc-256k-v1", or "fixed-<n>").
func (c *Chunking) UnmarshalText(text []byte) error {
	parsed, err := ChunkingFromTag(text)
	if err != nil {
		return err
	}
	*c = parsed
	return nil
}

// ChunkingFromTag reads what a record says. A size is written in digits with
// no zero in front, so each way of chunking has one spelling.
func ChunkingFromTag(tag []byte) (Chunking, error) {
	return chunkingFromTag(string(tag))
}

func chunkingFromTag(tag string) (Chunking, error) {
	unknown := func() (Chunking, error) {
		return Chunking{}, invalid("a record names a way of chunking that is not known")
	}
	if tag == ChunkingFastCDCV1 {
		return Chunking{}, nil
	}
	if tag == ChunkingFastCDC256kV1 {
		return Chunking{kind: chunkingFastCDC256kV1}, nil
	}
	digits, found := strings.CutPrefix(tag, chunkingFixedPrefix)
	if !found || digits == "" || len(digits) > 7 || digits[0] == '0' {
		return unknown()
	}
	var size uint32
	for at := 0; at < len(digits); at++ {
		if digits[at] < '0' || digits[at] > '9' {
			return unknown()
		}
		size = size*10 + uint32(digits[at]-'0')
	}
	chunking, err := FixedChunking(size)
	if err != nil {
		return unknown()
	}
	return chunking, nil
}

// CheckLength reports whether a chunk of length bytes fits, as a file's last
// chunk or as one before it.
func (c Chunking) CheckLength(length uint32, isLast bool) error {
	if err := c.check(); err != nil {
		return err
	}
	var fits bool
	switch c.kind {
	case chunkingFastCDCV1:
		fits = length >= 1 && length <= FastCDCMaxSize && (isLast || length > FastCDCMinSize)
	case chunkingFastCDC256kV1:
		fits = length >= 1 && length <= FastCDC256kMaxSize && (isLast || length > FastCDC256kMinSize)
	case chunkingFixed:
		if isLast {
			fits = length >= 1 && length <= c.fixed
		} else {
			fits = length == c.fixed
		}
	}
	if !fits {
		return invalid("a chunk has a length that the tree's way of chunking does not give")
	}
	return nil
}

// CountBounds gives the fewest and the most chunks that a file of size bytes
// can have.
func (c Chunking) CountBounds(size uint64) (fewest, most uint64) {
	if size == 0 {
		return 0, 0
	}
	switch c.kind {
	case chunkingFastCDCV1:
		return (size-1)/FastCDCMaxSize + 1, (size-1)/(FastCDCMinSize+1) + 1
	case chunkingFastCDC256kV1:
		return (size-1)/FastCDC256kMaxSize + 1, (size-1)/(FastCDC256kMinSize+1) + 1
	case chunkingFixed:
		if c.fixed == 0 {
			return 0, 0
		}
		count := (size-1)/uint64(c.fixed) + 1
		return count, count
	default:
		return 0, 0
	}
}

// CheckCount reports whether a file of size bytes can have count chunks.
func (c Chunking) CheckCount(size, count uint64) error {
	if err := c.check(); err != nil {
		return err
	}
	fewest, most := c.CountBounds(size)
	if count < fewest || count > most {
		return invalid("a file has a number of chunks that its size does not allow")
	}
	return nil
}

// FileList is a file: the list of its chunks, in the file's order.
type FileList struct {
	alg   HashAlg
	items []ChunkRef
	size  uint64
	hash  Hash
}

// NewFileList is the file with these chunks, in this order, hashed with alg.
// A chunk that occurs twice is listed twice. No chunks at all is the empty file.
func NewFileList(alg HashAlg, items []ChunkRef) (*FileList, error) {
	return newFileList(alg, append([]ChunkRef(nil), items...))
}

// newFileList is NewFileList for items that nothing else holds.
func newFileList(alg HashAlg, items []ChunkRef) (*FileList, error) {
	if !alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	for at := range items {
		if items[at].Hash.Alg() != alg {
			return nil, invalid("a chunk uses another hash algorithm than its file")
		}
		if err := items[at].check(); err != nil {
			return nil, err
		}
	}
	top, err := topOf(alg, fileTree, leavesOfItems(items))
	if err != nil {
		return nil, err
	}
	return &FileList{
		alg:   alg,
		items: items,
		size:  top.Size,
		hash:  FileHash(uint64(len(items)), top.Size, top.Hash),
	}, nil
}

// itemsOf reads the items of a whole list: alg.ListItemBytes() bytes for each
// chunk.
func itemsOf(alg HashAlg, bytes []byte) ([]ChunkRef, error) {
	if !alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	itemBytes := alg.ListItemBytes()
	if len(bytes)%itemBytes != 0 {
		return nil, invalid("a file's list is not a whole number of items")
	}
	r := reader{bytes: bytes, what: "a file's list"}
	items := make([]ChunkRef, 0, len(bytes)/itemBytes)
	for !r.isEmpty() {
		item, err := decodeChunkRef(&r, alg)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// DecodeFileList reads a whole list: alg.ListItemBytes() bytes for each chunk.
func DecodeFileList(alg HashAlg, bytes []byte) (*FileList, error) {
	items, err := itemsOf(alg, bytes)
	if err != nil {
		return nil, err
	}
	return newFileList(alg, items)
}

// Alg is the hash algorithm used by this file list.
func (l *FileList) Alg() HashAlg {
	return l.alg
}

// Encode gives the list's bytes.
func (l *FileList) Encode() []byte {
	out := make([]byte, 0, len(l.items)*l.alg.ListItemBytes())
	for _, item := range l.items {
		out = item.appendTo(out)
	}
	return out
}

// Items gives the file's chunks, in order. The slice is the list's own, and
// must not be changed.
func (l *FileList) Items() []ChunkRef {
	return l.items
}

// Count is how many chunks the file has.
func (l *FileList) Count() uint64 {
	return uint64(len(l.items))
}

// Size is how many bytes the file holds.
func (l *FileList) Size() uint64 {
	return l.size
}

// Hash is the file's hash. It covers the chunks, their order, how many there
// are and the size, and nothing about where the file sits.
func (l *FileList) Hash() Hash {
	return l.hash
}

// Target is the file as the thing above it names it.
func (l *FileList) Target() Target {
	return Target{Kind: KindFile, Hash: l.hash, Size: l.size}
}

// EncodedLen is how many bytes the list takes.
func (l *FileList) EncodedLen() uint64 {
	return uint64(len(l.items)) * uint64(l.alg.ListItemBytes())
}

// estimatedBytes is an approximate in-memory footprint of the decoded list.
func (l *FileList) estimatedBytes() uint64 {
	// ChunkRef is Hash (65 bytes) + Length (4 bytes) padded to 72 bytes.
	return uint64(len(l.items)) * 72
}

// MarshalJSON refuses JSON marshaling so private fields are never silently
// written as "{}".
func (l FileList) MarshalJSON() ([]byte, error) {
	return nil, invalid("scionic.FileList does not support JSON marshaling; use the binary format")
}

// UnmarshalJSON refuses JSON unmarshaling so private fields are never silently
// left empty.
func (l *FileList) UnmarshalJSON([]byte) error {
	return invalid("scionic.FileList does not support JSON unmarshaling; use the binary format")
}

// CheckChunking reports whether every chunk has a length that chunking gives.
func (l *FileList) CheckChunking(chunking Chunking) error {
	if err := chunking.CheckCount(l.size, l.Count()); err != nil {
		return err
	}
	last := len(l.items) - 1
	for at := range l.items {
		if err := chunking.CheckLength(l.items[at].Length, at == last); err != nil {
			return err
		}
	}
	return nil
}

// Open shows chunks start up to, not including, end. This hashes the whole
// list each time: keep an OpenFile to show many parts.
func (l *FileList) Open(start, end uint64) (*FileBranch, error) {
	tree, err := buildListTree(l.alg, fileTree, leavesOfItems(l.items))
	if err != nil {
		return nil, err
	}
	return l.openWith(tree, start, end)
}

func (l *FileList) openWith(tree *listTree, start, end uint64) (*FileBranch, error) {
	nodes, err := tree.open(start, end)
	if err != nil {
		return nil, err
	}
	return &FileBranch{
		alg:     l.alg,
		count:   l.Count(),
		start:   start,
		items:   append([]ChunkRef(nil), l.items[start:end]...),
		carried: nodes,
	}, nil
}

// OpenFile is a file's list with its tree kept, for showing many parts of
// it, and for finding the chunks that hold a stretch of bytes.
type OpenFile struct {
	list *FileList
	tree *listTree
	// starts is where each chunk starts, and after the last one the file's
	// size.
	starts []uint64
}

// NewOpenFile keeps the tree of a list.
func NewOpenFile(list *FileList) (*OpenFile, error) {
	if list == nil || !list.alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	tree, err := buildListTree(list.alg, fileTree, leavesOfItems(list.items))
	if err != nil {
		return nil, err
	}
	return openFileWith(list, tree), nil
}

// DecodeOpenFile reads a whole list as DecodeFileList does, and keeps its
// tree. The list is hashed once for both.
func DecodeOpenFile(alg HashAlg, bytes []byte) (*OpenFile, error) {
	items, err := itemsOf(alg, bytes)
	if err != nil {
		return nil, err
	}
	tree, err := buildListTree(alg, fileTree, leavesOfItems(items))
	if err != nil {
		return nil, err
	}
	top, err := tree.top()
	if err != nil {
		return nil, err
	}
	list := &FileList{
		alg:   alg,
		items: items,
		size:  top.Size,
		hash:  FileHash(uint64(len(items)), top.Size, top.Hash),
	}
	return openFileWith(list, tree), nil
}

func openFileWith(list *FileList, tree *listTree) *OpenFile {
	starts := make([]uint64, 0, len(list.items)+1)
	var at uint64
	for _, item := range list.items {
		starts = append(starts, at)
		at += uint64(item.Length)
	}
	starts = append(starts, at)
	return &OpenFile{list: list, tree: tree, starts: starts}
}

// Alg is the hash algorithm used by this file.
func (f *OpenFile) Alg() HashAlg {
	return f.list.alg
}

// List is the file's list.
func (f *OpenFile) List() *FileList {
	return f.list
}

// estimatedBytes is an approximate in-memory footprint of the open file.
func (f *OpenFile) estimatedBytes() uint64 {
	total := addSaturating(f.list.estimatedBytes(), f.tree.estimatedBytes())
	return addSaturating(total, uint64(len(f.starts))*8)
}

// StartOf gives the byte at which chunk index starts. The count gives the
// size.
func (f *OpenFile) StartOf(index uint64) (uint64, bool) {
	if index >= uint64(len(f.starts)) {
		return 0, false
	}
	return f.starts[index], true
}

// ChunksFor gives the chunks that hold the length bytes from offset: the
// first one's number, and the number after the last one. The stretch must
// lie inside the file and hold at least one byte.
func (f *OpenFile) ChunksFor(offset, length uint64) (first, after uint64, err error) {
	end := offset + length
	if length == 0 || end < offset || end > f.list.size {
		return 0, 0, invalid("a stretch of bytes is outside the file")
	}
	// Every chunk holds a byte, so the starts ascend and each is found.
	first = uint64(sort.Search(len(f.starts), func(index int) bool { return f.starts[index] > offset }) - 1)
	after = uint64(sort.Search(len(f.starts), func(index int) bool { return f.starts[index] >= end }))
	return first, after, nil
}

// Open shows chunks start up to, not including, end.
func (f *OpenFile) Open(start, end uint64) (*FileBranch, error) {
	return f.list.openWith(f.tree, start, end)
}

// OpenBytes shows the chunks that hold the length bytes from offset.
func (f *OpenFile) OpenBytes(offset, length uint64) (*FileBranch, error) {
	start, end, err := f.ChunksFor(offset, length)
	if err != nil {
		return nil, err
	}
	return f.Open(start, end)
}

// FileBranch is a branch of a file's list, with the nodes that stand for the rest
// of it.
type FileBranch struct {
	alg     HashAlg
	count   uint64
	start   uint64
	items   []ChunkRef
	carried []carried
}

// Alg is the hash algorithm used by this branch.
func (r *FileBranch) Alg() HashAlg {
	return r.alg
}

// Count is how many chunks the whole file is said to have.
func (r *FileBranch) Count() uint64 {
	return r.count
}

// Start is the number of the first chunk shown.
func (r *FileBranch) Start() uint64 {
	return r.start
}

// Items gives the chunks shown. The slice is the branch's own, and must not be
// changed.
func (r *FileBranch) Items() []ChunkRef {
	return r.items
}

// MarshalJSON refuses JSON marshaling so private fields are never silently
// written as "{}".
func (r FileBranch) MarshalJSON() ([]byte, error) {
	return nil, invalid("scionic.FileBranch does not support JSON marshaling; use the binary format")
}

// UnmarshalJSON refuses JSON unmarshaling so private fields are never silently
// left empty.
func (r *FileBranch) UnmarshalJSON([]byte) error {
	return invalid("scionic.FileBranch does not support JSON unmarshaling; use the binary format")
}

// Encode gives the branch's bytes.
func (r *FileBranch) Encode() []byte {
	carriedBytes := r.alg.DigestLen() + 8
	out := make([]byte, 0, 23+len(r.items)*r.alg.ListItemBytes()+len(r.carried)*carriedBytes)
	out = append(out, r.alg.Code())
	out = binary.BigEndian.AppendUint64(out, r.count)
	out = binary.BigEndian.AppendUint64(out, r.start)
	out = binary.BigEndian.AppendUint32(out, uint32(len(r.items)))
	for _, item := range r.items {
		out = item.appendTo(out)
	}
	out = binary.BigEndian.AppendUint16(out, uint16(len(r.carried)))
	for at := range r.carried {
		out = append(out, r.carried[at].node.Hash.rawBytes()...)
		out = binary.BigEndian.AppendUint64(out, r.carried[at].node.Size)
	}
	return out
}

// DecodeFileBranch reads a branch of a file's list.
func DecodeFileBranch(bytes []byte) (*FileBranch, error) {
	r := reader{bytes: bytes, what: "a branch of a file's list"}
	alg := r.alg()
	if r.err != nil {
		return nil, r.err
	}
	count, start, shownItems, err := branchHeader(&r)
	if err != nil {
		return nil, err
	}
	if shownItems == 0 || r.remaining()/alg.ListItemBytes() < shownItems {
		return nil, invalid("a branch of a file's list is cut short, or shows nothing")
	}
	items := make([]ChunkRef, 0, shownItems)
	for index := 0; index < shownItems; index++ {
		item, err := decodeChunkRef(&r, alg)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	carriedNodes, err := carriedCount(&r)
	if err != nil {
		return nil, err
	}
	var nodes []carried
	for index := 0; index < carriedNodes; index++ {
		over := Node{Hash: r.hash(alg), Size: r.u64()}
		if r.err != nil {
			return nil, r.err
		}
		nodes = append(nodes, carried{node: over})
	}
	if err := r.finish(); err != nil {
		return nil, err
	}
	return &FileBranch{alg: alg, count: count, start: start, items: items, carried: nodes}, nil
}

// Check checks the branch against the file it is said to be a part of, and
// gives the byte of the file at which the branch starts.
func (r *FileBranch) Check(file Target) (uint64, error) {
	return r.check(file, nil)
}

// CheckWithChunking is Check, with the chunks' lengths and their number held
// to a way of chunking too.
func (r *FileBranch) CheckWithChunking(file Target, chunking Chunking) (uint64, error) {
	return r.check(file, &chunking)
}

func (r *FileBranch) check(file Target, chunking *Chunking) (uint64, error) {
	if err := file.require(KindFile); err != nil {
		return 0, err
	}
	if !r.alg.Valid() {
		return 0, invalid("an unknown hash algorithm")
	}
	if err := file.requireAlg(r.alg); err != nil {
		return 0, err
	}
	if chunking != nil {
		if err := chunking.CheckCount(file.Size, r.count); err != nil {
			return 0, err
		}
		for at := range r.items {
			place := r.start + uint64(at)
			if err := chunking.CheckLength(r.items[at].Length, place+1 == r.count); err != nil {
				return 0, err
			}
		}
	}
	result, err := checkBranch(r.alg, fileTree, r.count, r.start, leavesOfItems(r.items), r.carried)
	if err != nil {
		return 0, err
	}
	if err := confirm(file, r.count, result.top); err != nil {
		return 0, err
	}
	return result.offset, nil
}

// branchHeader reads what every branch starts with: how many items the whole list
// has, the place of the first one shown, and how many are shown.
func branchHeader(r *reader) (count, start uint64, shownItems int, err error) {
	count = r.u64()
	start = r.u64()
	number := r.u32()
	if r.err != nil {
		return 0, 0, 0, r.err
	}
	end := start + uint64(number)
	if count > MaxListItems || end < start || end > count {
		return 0, 0, 0, invalid("a branch lies outside its list")
	}
	if uint64(number) > uint64(maxInt) {
		return 0, 0, 0, invalid("a branch lies outside its list")
	}
	return count, start, int(number), nil
}

const maxInt = int(^uint(0) >> 1)

func carriedCount(r *reader) (int, error) {
	count := int(r.u16())
	if r.err != nil {
		return 0, r.err
	}
	if count > MaxCarriedNodes {
		return 0, invalid("a branch carries more nodes than any list needs")
	}
	return count, nil
}

// FolderList is a folder: the list of its entries, sorted by name, with no
// name twice.
type FolderList struct {
	alg        HashAlg
	entries    []Entry
	size       uint64
	hash       Hash
	encodedLen uint64
}

// NewFolderList is the folder with these entries, hashed with alg. They must
// be in the order of their names' bytes, with no name twice. No entries is
// the empty folder.
func NewFolderList(alg HashAlg, entries []Entry) (*FolderList, error) {
	return newFolderList(alg, append([]Entry(nil), entries...))
}

// newFolderList is NewFolderList for entries that nothing else holds.
func newFolderList(alg HashAlg, entries []Entry) (*FolderList, error) {
	if !alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	var encodedLen uint64
	for at := range entries {
		if entries[at].name == "" {
			return nil, invalid("an entry of a folder was not made as an entry")
		}
		if entries[at].Alg() != alg {
			return nil, invalid("an entry uses another hash algorithm than its folder")
		}
		encodedLen += uint64(entries[at].EncodedLen())
	}
	top, err := topOf(alg, folderTree, leavesOf(entries))
	if err != nil {
		return nil, err
	}
	return &FolderList{
		alg:        alg,
		entries:    entries,
		size:       top.Size,
		hash:       FolderHash(uint64(len(entries)), top.Size, top.Hash),
		encodedLen: encodedLen,
	}, nil
}

// entriesOf reads the entries of a whole list, one after another.
func entriesOf(alg HashAlg, bytes []byte) ([]Entry, error) {
	if !alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	r := reader{bytes: bytes, what: "a folder's list"}
	var entries []Entry
	for !r.isEmpty() {
		entry, err := decodeEntry(&r, alg)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// DecodeFolderList reads a whole list: its entries, one after another.
func DecodeFolderList(alg HashAlg, bytes []byte) (*FolderList, error) {
	entries, err := entriesOf(alg, bytes)
	if err != nil {
		return nil, err
	}
	return newFolderList(alg, entries)
}

// Alg is the hash algorithm used by this folder list.
func (l *FolderList) Alg() HashAlg {
	return l.alg
}

// Encode gives the list's bytes.
func (l *FolderList) Encode() []byte {
	out := make([]byte, 0, l.encodedLen)
	for at := range l.entries {
		out = l.entries[at].appendTo(out)
	}
	return out
}

// Entries gives the folder's entries, in the order of their names. The slice
// is the list's own, and must not be changed.
func (l *FolderList) Entries() []Entry {
	return l.entries
}

// Count is how many entries the folder has.
func (l *FolderList) Count() uint64 {
	return uint64(len(l.entries))
}

// Size is how many bytes of file content are under the folder.
func (l *FolderList) Size() uint64 {
	return l.size
}

// Hash is the folder's hash. It covers every entry: its name, its kind, its
// size, its hash and its extra data. It does not cover a name for the folder
// itself.
func (l *FolderList) Hash() Hash {
	return l.hash
}

// Target is the folder as the thing above it names it.
func (l *FolderList) Target() Target {
	return Target{Kind: KindFolder, Hash: l.hash, Size: l.size}
}

// EncodedLen is how many bytes the list takes.
func (l *FolderList) EncodedLen() uint64 {
	return l.encodedLen
}

// estimatedBytes is an approximate in-memory footprint of the decoded list.
func (l *FolderList) estimatedBytes() uint64 {
	// Entry is name (16) + Target (88) + ExtraData slice (24) = 128 bytes.
	const entryBytes = 128
	var total uint64
	for at := range l.entries {
		entry := &l.entries[at]
		total = addSaturating(total, entryBytes)
		total = addSaturating(total, uint64(len(entry.name)))
		total = addSaturating(total, entry.extra.estimatedBytes())
	}
	return total
}

// MarshalJSON refuses JSON marshaling so private fields are never silently
// written as "{}".
func (l FolderList) MarshalJSON() ([]byte, error) {
	return nil, invalid("scionic.FolderList does not support JSON marshaling; use the binary format")
}

// UnmarshalJSON refuses JSON unmarshaling so private fields are never silently
// left empty.
func (l *FolderList) UnmarshalJSON([]byte) error {
	return invalid("scionic.FolderList does not support JSON unmarshaling; use the binary format")
}

// Get gives the entry with this name.
func (l *FolderList) Get(name string) (Entry, bool) {
	at := sort.Search(len(l.entries), func(index int) bool { return l.entries[index].name >= name })
	if at < len(l.entries) && l.entries[at].name == name {
		return l.entries[at], true
	}
	return Entry{}, false
}

// PlaceOf gives the one place where name can be: that of the last entry
// whose name does not sort after it, or the first place. An empty folder has
// none.
func (l *FolderList) PlaceOf(name string) (uint64, bool) {
	if len(l.entries) == 0 {
		return 0, false
	}
	notAfter := sort.Search(len(l.entries), func(index int) bool { return l.entries[index].name > name })
	if notAfter == 0 {
		return 0, true
	}
	return uint64(notAfter - 1), true
}

// Open shows entries start up to, not including, end. This hashes the whole
// list each time: keep an OpenFolder to show many parts.
func (l *FolderList) Open(start, end uint64) (*FolderBranch, error) {
	tree, err := buildListTree(l.alg, folderTree, leavesOf(l.entries))
	if err != nil {
		return nil, err
	}
	return l.openWith(tree, start, end)
}

// OpenName shows the entry at the one place where name can be. It answers
// whether the folder has the name, whichever way the answer falls.
func (l *FolderList) OpenName(name string) (*FolderBranch, error) {
	tree, err := buildListTree(l.alg, folderTree, leavesOf(l.entries))
	if err != nil {
		return nil, err
	}
	return l.openNameWith(tree, name)
}

func (l *FolderList) openWith(tree *listTree, start, end uint64) (*FolderBranch, error) {
	nodes, err := tree.open(start, end)
	if err != nil {
		return nil, err
	}
	return &FolderBranch{
		alg:     l.alg,
		count:   l.Count(),
		start:   start,
		entries: append([]Entry(nil), l.entries[start:end]...),
		carried: nodes,
	}, nil
}

func (l *FolderList) openNameWith(tree *listTree, name string) (*FolderBranch, error) {
	if err := CheckName(name); err != nil {
		return nil, err
	}
	place, found := l.PlaceOf(name)
	if !found {
		return &FolderBranch{alg: l.alg}, nil
	}
	return l.openWith(tree, place, place+1)
}

// OpenFolder is a folder's list with its tree kept, for showing many parts
// of it.
type OpenFolder struct {
	list *FolderList
	tree *listTree
}

// NewOpenFolder keeps the tree of a list.
func NewOpenFolder(list *FolderList) (*OpenFolder, error) {
	if list == nil || !list.alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	tree, err := buildListTree(list.alg, folderTree, leavesOf(list.entries))
	if err != nil {
		return nil, err
	}
	return &OpenFolder{list: list, tree: tree}, nil
}

// DecodeOpenFolder reads a whole list as DecodeFolderList does, and keeps
// its tree. The list is hashed once for both.
func DecodeOpenFolder(alg HashAlg, bytes []byte) (*OpenFolder, error) {
	entries, err := entriesOf(alg, bytes)
	if err != nil {
		return nil, err
	}
	tree, err := buildListTree(alg, folderTree, leavesOf(entries))
	if err != nil {
		return nil, err
	}
	top, err := tree.top()
	if err != nil {
		return nil, err
	}
	var encodedLen uint64
	for at := range entries {
		encodedLen += uint64(entries[at].EncodedLen())
	}
	list := &FolderList{
		alg:        alg,
		entries:    entries,
		size:       top.Size,
		hash:       FolderHash(uint64(len(entries)), top.Size, top.Hash),
		encodedLen: encodedLen,
	}
	return &OpenFolder{list: list, tree: tree}, nil
}

// Alg is the hash algorithm used by this folder.
func (f *OpenFolder) Alg() HashAlg {
	return f.list.alg
}

// List is the folder's list.
func (f *OpenFolder) List() *FolderList {
	return f.list
}

// estimatedBytes is an approximate in-memory footprint of the open folder.
func (f *OpenFolder) estimatedBytes() uint64 {
	return addSaturating(f.list.estimatedBytes(), f.tree.estimatedBytes())
}

// Open shows entries start up to, not including, end.
func (f *OpenFolder) Open(start, end uint64) (*FolderBranch, error) {
	return f.list.openWith(f.tree, start, end)
}

// OpenName shows the entry at the one place where name can be.
func (f *OpenFolder) OpenName(name string) (*FolderBranch, error) {
	return f.list.openNameWith(f.tree, name)
}

// FolderBranch is a branch of a folder's list, with the nodes that stand for the
// rest of it. A branch of an empty folder shows nothing, and carries nothing.
type FolderBranch struct {
	alg     HashAlg
	count   uint64
	start   uint64
	entries []Entry
	carried []carried
}

// EmptyFolderBranch is the branch of an empty folder hashed with alg: it shows
// nothing, and carries nothing.
func EmptyFolderBranch(alg HashAlg) (*FolderBranch, error) {
	if !alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	return &FolderBranch{alg: alg}, nil
}

// Alg is the hash algorithm used by this branch.
func (r *FolderBranch) Alg() HashAlg {
	return r.alg
}

// Count is how many entries the whole folder is said to have.
func (r *FolderBranch) Count() uint64 {
	return r.count
}

// Start is the place of the first entry shown.
func (r *FolderBranch) Start() uint64 {
	return r.start
}

// Entries gives the entries shown. The slice is the branch's own, and must not
// be changed.
func (r *FolderBranch) Entries() []Entry {
	return r.entries
}

// MarshalJSON refuses JSON marshaling so private fields are never silently
// written as "{}".
func (r FolderBranch) MarshalJSON() ([]byte, error) {
	return nil, invalid("scionic.FolderBranch does not support JSON marshaling; use the binary format")
}

// UnmarshalJSON refuses JSON unmarshaling so private fields are never silently
// left empty.
func (r *FolderBranch) UnmarshalJSON([]byte) error {
	return invalid("scionic.FolderBranch does not support JSON unmarshaling; use the binary format")
}

// Encode gives the branch's bytes.
func (r *FolderBranch) Encode() []byte {
	var out []byte
	out = append(out, r.alg.Code())
	out = binary.BigEndian.AppendUint64(out, r.count)
	out = binary.BigEndian.AppendUint64(out, r.start)
	out = binary.BigEndian.AppendUint32(out, uint32(len(r.entries)))
	for at := range r.entries {
		out = r.entries[at].appendTo(out)
	}
	out = binary.BigEndian.AppendUint16(out, uint16(len(r.carried)))
	for at := range r.carried {
		out = append(out, r.carried[at].node.Hash.rawBytes()...)
		out = binary.BigEndian.AppendUint64(out, r.carried[at].node.Size)
		out = binary.BigEndian.AppendUint16(out, uint16(len(r.carried[at].firstName)))
		out = append(out, r.carried[at].firstName...)
	}
	return out
}

// DecodeFolderBranch reads a branch of a folder's list.
func DecodeFolderBranch(bytes []byte) (*FolderBranch, error) {
	r := reader{bytes: bytes, what: "a branch of a folder's list"}
	alg := r.alg()
	if r.err != nil {
		return nil, r.err
	}
	count, start, shownEntries, err := branchHeader(&r)
	if err != nil {
		return nil, err
	}
	if (shownEntries == 0) != (count == 0) {
		return nil, invalid("a branch of a folder's list shows nothing")
	}
	if r.remaining()/alg.MinEntryBytes() < shownEntries {
		return nil, invalid("a branch of a folder's list is cut short")
	}
	entries := make([]Entry, 0, shownEntries)
	for index := 0; index < shownEntries; index++ {
		entry, err := decodeEntry(&r, alg)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	carriedNodes, err := carriedCount(&r)
	if err != nil {
		return nil, err
	}
	var nodes []carried
	for index := 0; index < carriedNodes; index++ {
		over := Node{Hash: r.hash(alg), Size: r.u64()}
		nameLen := int(r.u16())
		if r.err != nil {
			return nil, r.err
		}
		// The first carried node of a branch that does not start the list is
		// the node that begins the list. No fork hashes a name for it, so
		// it comes with none. Every other one comes with a name.
		beginsTheList := index == 0 && start > 0
		if beginsTheList != (nameLen == 0) {
			if beginsTheList {
				return nil, invalid("the carried node that begins a folder's list has a name")
			}
			return nil, invalid("a carried node of a folder's list has no name")
		}
		if nameLen > MaxNameBytes {
			return nil, invalid("a carried name is longer than 255 bytes")
		}
		name := r.take(nameLen)
		if r.err != nil {
			return nil, r.err
		}
		nodes = append(nodes, carried{node: over, firstName: string(name)})
	}
	if err := r.finish(); err != nil {
		return nil, err
	}
	if count == 0 && len(nodes) != 0 {
		return nil, invalid("a branch of an empty folder carries nodes")
	}
	return &FolderBranch{alg: alg, count: count, start: start, entries: entries, carried: nodes}, nil
}

// Check checks the branch against the folder it is said to be a part of. Every
// entry shown is then an entry of that folder, at the place where a search
// for its name ends.
func (r *FolderBranch) Check(folder Target) error {
	if err := folder.require(KindFolder); err != nil {
		return err
	}
	if !r.alg.Valid() {
		return invalid("an unknown hash algorithm")
	}
	if err := folder.requireAlg(r.alg); err != nil {
		return err
	}
	if r.count == 0 {
		if len(r.entries) != 0 || len(r.carried) != 0 || r.start != 0 {
			return invalid("a branch of an empty folder shows something")
		}
		return confirm(folder, 0, emptyListNode(r.alg))
	}
	result, err := checkBranch(r.alg, folderTree, r.count, r.start, leavesOf(r.entries), r.carried)
	if err != nil {
		return err
	}
	return confirm(folder, r.count, result.top)
}

// CheckName checks the branch as the answer to "what is under name in this
// folder". It gives the entry, or false when the folder has no entry of that
// name. Either answer is proven: the branch must show the one place where the
// name can be.
func (r *FolderBranch) CheckName(folder Target, name string) (Entry, bool, error) {
	if err := CheckName(name); err != nil {
		return Entry{}, false, err
	}
	if err := folder.require(KindFolder); err != nil {
		return Entry{}, false, err
	}
	if !r.alg.Valid() {
		return Entry{}, false, invalid("an unknown hash algorithm")
	}
	if err := folder.requireAlg(r.alg); err != nil {
		return Entry{}, false, err
	}
	if r.count == 0 {
		return Entry{}, false, r.Check(folder)
	}
	if len(r.entries) != 1 {
		return Entry{}, false, invalid("a name is answered by one entry, and no more")
	}
	entry := r.entries[0]
	over, _ := entry.leafWith(nil)
	result, present, err := checkLookup(r.alg, r.count, r.start, leaf{node: over, name: entry.name}, name, r.carried)
	if err != nil {
		return Entry{}, false, err
	}
	if err := confirm(folder, r.count, result.top); err != nil {
		return Entry{}, false, err
	}
	if !present {
		return Entry{}, false, nil
	}
	return entry, true, nil
}

// Totals is what a tree says about itself as a whole: how much a store has
// to keep for it. Each counts a thing once, however often the tree uses it.
type Totals struct {
	// Chunks is how many different chunks the tree has.
	Chunks uint64
	// ChunkBytes is how many bytes those chunks hold.
	ChunkBytes uint64
	// ListBytes is how many bytes the lists of its different files and
	// folders take.
	ListBytes uint64
}

// Record is a tree's record: the file or folder on top, the tree's totals,
// and its extra data. The hash of the record is the tree's root.
type Record struct {
	top      Target
	totals   Totals
	extra    ExtraData
	chunking Chunking
}

// NewRecord is the record of a tree with top on top. How the tree was chunked is
// written into the extra data, in place of anything the caller put under
// that name.
func NewRecord(top Target, totals Totals, chunking Chunking, extra ExtraData) (*Record, error) {
	if _, err := kindFromByte(byte(top.Kind)); err != nil {
		return nil, err
	}
	if !top.Alg().Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	if err := chunking.check(); err != nil {
		return nil, err
	}
	if err := extra.checkNoReserved(); err != nil {
		return nil, err
	}
	extra, err := extra.Without(ChunkingKey).WithText(ChunkingKey, chunking.Tag())
	if err != nil {
		return nil, err
	}
	if err := checkTotals(top, totals); err != nil {
		return nil, err
	}
	return &Record{top: top, totals: totals, extra: extra, chunking: chunking}, nil
}

// DecodeRecord reads a record.
func DecodeRecord(bytes []byte) (*Record, error) {
	r := reader{bytes: bytes, what: "a record"}
	mark := r.u8()
	if r.err != nil {
		return nil, r.err
	}
	if mark != recordMark {
		return nil, invalid("a record does not start with its mark")
	}
	alg := r.alg()
	if r.err != nil {
		return nil, r.err
	}
	kindByte := r.u8()
	if r.err != nil {
		return nil, r.err
	}
	kind, err := kindFromByte(kindByte)
	if err != nil {
		return nil, err
	}
	size := r.u64()
	hash := r.hash(alg)
	var totals Totals
	totals.Chunks = r.u64()
	totals.ChunkBytes = r.u64()
	totals.ListBytes = r.u64()
	if r.err != nil {
		return nil, r.err
	}
	extra, err := decodeExtraData(&r)
	if err != nil {
		return nil, err
	}
	if err := r.finish(); err != nil {
		return nil, err
	}
	tag, found := extra.raw(ChunkingKey)
	if !found {
		return nil, invalid("a record does not say how the tree was chunked")
	}
	chunking, err := chunkingFromTag(tag)
	if err != nil {
		return nil, err
	}
	top := Target{Kind: kind, Hash: hash, Size: size}
	if err := checkTotals(top, totals); err != nil {
		return nil, err
	}
	return &Record{top: top, totals: totals, extra: extra, chunking: chunking}, nil
}

// Alg is the hash algorithm used by this tree.
func (r *Record) Alg() HashAlg {
	return r.top.Hash.Alg()
}

// Encode gives the record's bytes.
func (r *Record) Encode() []byte {
	alg := r.Alg()
	out := make([]byte, 0, alg.RecordFixedBytes()+r.extra.encodedLen())
	out = append(out, recordMark, alg.Code(), byte(r.top.Kind))
	out = binary.BigEndian.AppendUint64(out, r.top.Size)
	out = append(out, r.top.Hash.rawBytes()...)
	out = binary.BigEndian.AppendUint64(out, r.totals.Chunks)
	out = binary.BigEndian.AppendUint64(out, r.totals.ChunkBytes)
	out = binary.BigEndian.AppendUint64(out, r.totals.ListBytes)
	return r.extra.appendTo(out)
}

// Root is the tree's root: the hash of the record.
func (r *Record) Root() Root {
	return RootOfRecord(r.Alg(), r.Encode())
}

// Top is the file or folder on top of the tree.
func (r *Record) Top() Target {
	return r.top
}

// Totals gives the tree's totals.
func (r *Record) Totals() Totals {
	return r.totals
}

// Extra is the record's extra data.
func (r *Record) Extra() ExtraData {
	return r.extra
}

// Chunking is how the tree's files were chunked.
func (r *Record) Chunking() Chunking {
	return r.chunking
}

// MarshalJSON refuses JSON marshaling so private fields are never silently
// written as "{}".
func (r Record) MarshalJSON() ([]byte, error) {
	return nil, invalid("scionic.Record does not support JSON marshaling; use the binary format")
}

// UnmarshalJSON refuses JSON unmarshaling so private fields are never silently
// left empty.
func (r *Record) UnmarshalJSON([]byte) error {
	return invalid("scionic.Record does not support JSON unmarshaling; use the binary format")
}

var (
	_ encoding.TextMarshaler   = Chunking{}
	_ encoding.TextUnmarshaler = (*Chunking)(nil)
	_ json.Marshaler           = ExtraData{}
	_ json.Unmarshaler         = (*ExtraData)(nil)
	_ json.Marshaler           = Entry{}
	_ json.Unmarshaler         = (*Entry)(nil)
	_ json.Marshaler           = FileList{}
	_ json.Unmarshaler         = (*FileList)(nil)
	_ json.Marshaler           = FileBranch{}
	_ json.Unmarshaler         = (*FileBranch)(nil)
	_ json.Marshaler           = FolderList{}
	_ json.Unmarshaler         = (*FolderList)(nil)
	_ json.Marshaler           = FolderBranch{}
	_ json.Unmarshaler         = (*FolderBranch)(nil)
	_ json.Marshaler           = Record{}
	_ json.Unmarshaler         = (*Record)(nil)
)

// checkTotals holds a record's numbers to what must hold between them in
// any tree. Whether the totals are right is checked against the whole tree.
func checkTotals(top Target, totals Totals) error {
	if !top.Alg().Valid() {
		return invalid("an unknown hash algorithm")
	}
	itemBytes := uint64(top.Alg().ListItemBytes())
	fits := totals.Chunks <= totals.ChunkBytes && totals.ChunkBytes <= top.Size
	if high, most := bits.Mul64(totals.Chunks, MaxChunkBytes); high == 0 && totals.ChunkBytes > most {
		fits = false
	}
	if high, least := bits.Mul64(totals.Chunks, itemBytes); high != 0 || totals.ListBytes < least {
		fits = false
	}
	if top.Kind != KindFolder && totals.ListBytes%itemBytes != 0 {
		fits = false
	}
	if !fits {
		return invalid("a record's totals cannot belong to any tree")
	}
	return nil
}
