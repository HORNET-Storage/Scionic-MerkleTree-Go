package scionic

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha3"
	"fmt"
	"strings"
)

const (
	base32Alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	hexAlphabet    = "0123456789abcdef"

	// MaxDigestBytes is the largest digest length of any supported hash
	// algorithm (SHA3-512: 64 bytes).
	MaxDigestBytes = 64
)

// cidv1Raw is the CIDv1 version byte and raw binary multicodec byte.
var cidv1Raw = [2]byte{0x01, 0x55}

// HashAlg is the hash algorithm used throughout a Scionic Merkle tree.
//
// Values are the permanent IPFS multihash codes, so every root CID
// self-describes the hash algorithm used for the entire tree — chunks,
// classic list Merkle trees, file/folder owner hashes, and the record root.
type HashAlg uint8

const (
	// HashAlgSHA256 is SHA-256 (multihash 0x12, 32-byte digest). Default.
	HashAlgSHA256 HashAlg = 0x12
	// HashAlgSHA3_512 is SHA3-512 (multihash 0x14, 64-byte digest, NIST Category 5).
	HashAlgSHA3_512 HashAlg = 0x14
)

// HashAlgFromCode reads a supported multihash code.
func HashAlgFromCode(code uint8) (HashAlg, bool) {
	switch HashAlg(code) {
	case HashAlgSHA256:
		return HashAlgSHA256, true
	case HashAlgSHA3_512:
		return HashAlgSHA3_512, true
	default:
		return 0, false
	}
}

// ParseHashAlg reads a canonical multihash name ("sha2-256" or "sha3-512").
func ParseHashAlg(name string) (HashAlg, error) {
	switch name {
	case "sha2-256":
		return HashAlgSHA256, nil
	case "sha3-512":
		return HashAlgSHA3_512, nil
	default:
		return 0, invalid(fmt.Sprintf("unknown hash algorithm: %q", name))
	}
}

// resolveHashAlg resolves an optional HashAlg where the zero value defaults to
// HashAlgSHA256 and any other unsupported value is refused.
func resolveHashAlg(alg HashAlg) (HashAlg, error) {
	if alg == 0 {
		return HashAlgSHA256, nil
	}
	if !alg.Valid() {
		return 0, invalid("an unknown hash algorithm")
	}
	return alg, nil
}

// Code is the permanent multihash code (0x12 for SHA-256, 0x14 for SHA3-512).
func (a HashAlg) Code() uint8 {
	return uint8(a)
}

// Valid reports whether a is a supported hash algorithm.
func (a HashAlg) Valid() bool {
	return a == HashAlgSHA256 || a == HashAlgSHA3_512
}

// DigestLen is the digest width in bytes: 32 for SHA-256, 64 for SHA3-512.
// An invalid algorithm returns 0.
func (a HashAlg) DigestLen() int {
	switch a {
	case HashAlgSHA256:
		return 32
	case HashAlgSHA3_512:
		return 64
	default:
		return 0
	}
}

// ListItemBytes is how many bytes one item of a file's list takes: DigestLen + 4.
func (a HashAlg) ListItemBytes() int {
	if !a.Valid() {
		return 0
	}
	return a.DigestLen() + 4
}

// MinEntryBytes is the fewest bytes one entry of a folder's list takes:
// a 1-byte name and empty extra data (1 + 8 + DigestLen + 2 + 1 + 2).
func (a HashAlg) MinEntryBytes() int {
	if !a.Valid() {
		return 0
	}
	return 14 + a.DigestLen()
}

// MaxEntryBytes is the most bytes one entry of a folder's list may take.
func (a HashAlg) MaxEntryBytes() int {
	if !a.Valid() {
		return 0
	}
	return 11 + a.DigestLen() + MaxNameBytes + MaxExtraBytes
}

// RecordFixedBytes is the fixed prefix bytes of a record before extra data
// (0x20 + alg + kind + size + hash + 3 * totals).
func (a HashAlg) RecordFixedBytes() int {
	if !a.Valid() {
		return 0
	}
	return 35 + a.DigestLen()
}

// MaxRecordBytes is the most bytes a record using this hash algorithm may take.
func (a HashAlg) MaxRecordBytes() int {
	if !a.Valid() {
		return 0
	}
	return a.RecordFixedBytes() + MaxExtraBytes
}

// CIDPrefix is the four-byte CIDv1 raw + multihash header
// ([0x01, 0x55, Code(), DigestLen()]).
func (a HashAlg) CIDPrefix() [4]byte {
	return [4]byte{cidv1Raw[0], cidv1Raw[1], a.Code(), byte(a.DigestLen())}
}

// Name is the canonical multihash name ("sha2-256" or "sha3-512").
func (a HashAlg) Name() string {
	switch a {
	case HashAlgSHA256:
		return "sha2-256"
	case HashAlgSHA3_512:
		return "sha3-512"
	default:
		return ""
	}
}

// String is the canonical multihash name for supported algorithms.
func (a HashAlg) String() string {
	if name := a.Name(); name != "" {
		return name
	}
	return fmt.Sprintf("HashAlg(0x%02x)", uint8(a))
}

// base32Lower writes bytes as lowercase base32 with no padding.
func base32Lower(input []byte) string {
	var output strings.Builder
	output.Grow((len(input)*8 + 4) / 5)
	var accumulator uint32
	var bits uint
	for _, value := range input {
		accumulator = accumulator<<8 | uint32(value)
		bits += 8
		for bits >= 5 {
			bits -= 5
			output.WriteByte(base32Alphabet[(accumulator>>bits)&0x1f])
		}
	}
	if bits != 0 {
		output.WriteByte(base32Alphabet[(accumulator<<(5-bits))&0x1f])
	}
	return output.String()
}

// base32LowerDecode reads lowercase base32 with no padding. A letter outside
// the alphabet is an error, and so are bits left over that are not zero.
func base32LowerDecode(input string) ([]byte, error) {
	output := make([]byte, 0, len(input)*5/8)
	var accumulator uint32
	var bits uint
	for at := 0; at < len(input); at++ {
		letter := input[at]
		var value byte
		switch {
		case letter >= 'a' && letter <= 'z':
			value = letter - 'a'
		case letter >= '2' && letter <= '7':
			value = letter - '2' + 26
		default:
			return nil, &Error{kind: kindInvalidBase32}
		}
		accumulator = accumulator<<5 | uint32(value)
		bits += 5
		if bits >= 8 {
			bits -= 8
			output = append(output, byte(accumulator>>bits))
			accumulator &= 1<<bits - 1
		}
	}
	if bits != 0 && accumulator != 0 {
		return nil, &Error{kind: kindInvalidBase32}
	}
	return output, nil
}

func hexLower(input []byte) string {
	output := make([]byte, 0, len(input)*2)
	for _, value := range input {
		output = append(output, hexAlphabet[value>>4], hexAlphabet[value&0x0f])
	}
	return string(output)
}

// hexLowerDecode reads lowercase hex into output, which it must fill exactly.
func hexLowerDecode(input string, output []byte) error {
	if len(input) != len(output)*2 {
		return &Error{kind: kindInvalidHex}
	}
	for at := range output {
		high, ok := hexValue(input[2*at])
		low, alsoOK := hexValue(input[2*at+1])
		if !ok || !alsoOK {
			return &Error{kind: kindInvalidHex}
		}
		output[at] = high<<4 | low
	}
	return nil
}

func hexValue(letter byte) (byte, bool) {
	switch {
	case letter >= '0' && letter <= '9':
		return letter - '0', true
	case letter >= 'a' && letter <= 'f':
		return letter - 'a' + 10, true
	}
	return 0, false
}

// Hash is a content hash tagged with its [HashAlg]: of a chunk's bytes, or of
// the bytes that describe a file, a folder, a list Merkle node, or a tree
// record.
//
// Unused trailing bytes past alg.DigestLen() are always zero, so Hash values
// are comparable and usable directly as map keys.
type Hash struct {
	alg   HashAlg
	bytes [MaxDigestBytes]byte
}

// ZeroHash is what an empty list has in place of a hash for alg:
// alg.DigestLen() zero bytes.
func ZeroHash(alg HashAlg) Hash {
	return Hash{alg: alg}
}

// HashOf is the hash of data under alg. It panics if alg is not a supported
// [HashAlg].
func HashOf(alg HashAlg, data []byte) Hash {
	switch alg {
	case HashAlgSHA256:
		return HashFromSHA256(sha256.Sum256(data))
	case HashAlgSHA3_512:
		return HashFromSHA3_512(sha3.Sum512(data))
	default:
		panic(fmt.Sprintf("scionic: unsupported hash algorithm 0x%02x", uint8(alg)))
	}
}

// SHA256 is the SHA-256 hash of data.
func SHA256(data []byte) Hash {
	return HashFromSHA256(sha256.Sum256(data))
}

// SHA3_512 is the SHA3-512 hash of data.
func SHA3_512(data []byte) Hash {
	return HashFromSHA3_512(sha3.Sum512(data))
}

// HashFromSHA256 builds a SHA-256 hash from 32 digest bytes.
func HashFromSHA256(digest [32]byte) Hash {
	h := Hash{alg: HashAlgSHA256}
	copy(h.bytes[:32], digest[:])
	return h
}

// HashFromSHA3_512 builds a SHA3-512 hash from 64 digest bytes.
func HashFromSHA3_512(digest [64]byte) Hash {
	return Hash{alg: HashAlgSHA3_512, bytes: digest}
}

// HashFromSlice reads a hash of alg from an exact-length digest slice.
func HashFromSlice(alg HashAlg, digest []byte) (Hash, error) {
	if !alg.Valid() {
		return Hash{}, invalid("an unknown hash algorithm")
	}
	expected := alg.DigestLen()
	if len(digest) != expected {
		return Hash{}, invalid(fmt.Sprintf("a %s hash is not %d bytes", alg.Name(), expected))
	}
	h := Hash{alg: alg}
	copy(h.bytes[:expected], digest)
	return h, nil
}

// HashFromHex reads lowercase hex of the exact width required by alg.
func HashFromHex(alg HashAlg, text string) (Hash, error) {
	if !alg.Valid() {
		return Hash{}, invalid("an unknown hash algorithm")
	}
	h := Hash{alg: alg}
	if err := hexLowerDecode(text, h.bytes[:alg.DigestLen()]); err != nil {
		return Hash{}, err
	}
	return h, nil
}

// ParseCID reads a canonical CIDv1 raw string into its self-describing [Hash].
// Only canonical lowercase unpadded base32 with a supported multihash code
// (0x12 SHA-256 or 0x14 SHA3-512) and exact digest length is accepted.
func ParseCID(text string) (Hash, error) {
	notARoot := &Error{kind: kindInvalidRoot, Detail: first120(text)}
	if !strings.HasPrefix(text, "b") {
		return Hash{}, notARoot
	}
	raw, err := base32LowerDecode(text[1:])
	if err != nil || len(raw) < 4 || raw[0] != cidv1Raw[0] || raw[1] != cidv1Raw[1] {
		return Hash{}, notARoot
	}
	alg, ok := HashAlgFromCode(raw[2])
	if !ok {
		return Hash{}, notARoot
	}
	expectedLen := alg.DigestLen()
	if int(raw[3]) != expectedLen || len(raw) != 4+expectedLen {
		return Hash{}, notARoot
	}
	hash, err := HashFromSlice(alg, raw[4:])
	if err != nil || hash.CID() != text {
		return Hash{}, notARoot
	}
	return hash, nil
}

// Alg is the algorithm that produced this hash.
func (h Hash) Alg() HashAlg {
	return h.alg
}

// DigestLen is the digest width in bytes (32 for SHA-256, 64 for SHA3-512).
func (h Hash) DigestLen() int {
	return h.alg.DigestLen()
}

// rawBytes returns a slice of the active digest bytes without allocating.
func (h *Hash) rawBytes() []byte {
	return h.bytes[:h.alg.DigestLen()]
}

// Bytes returns a copy of the raw digest bytes (32 for SHA-256, 64 for SHA3-512).
func (h Hash) Bytes() []byte {
	n := h.alg.DigestLen()
	out := make([]byte, n)
	copy(out, h.bytes[:n])
	return out
}

// Hex is the digest as lowercase hex (64 chars for SHA-256, 128 for SHA3-512).
func (h Hash) Hex() string {
	return hexLower(h.rawBytes())
}

// String is the digest as lowercase hex.
func (h Hash) String() string {
	return h.Hex()
}

// CID encodes this hash as a canonical CIDv1 raw string ("bafkrei..." for
// SHA-256, "bafkriq..." for SHA3-512).
func (h Hash) CID() string {
	n := h.alg.DigestLen()
	var buf [4 + MaxDigestBytes]byte
	prefix := h.alg.CIDPrefix()
	copy(buf[:4], prefix[:])
	copy(buf[4:4+n], h.bytes[:n])
	return "b" + base32Lower(buf[:4+n])
}

// IsZero reports whether all digest bytes are zero, which is what an empty
// list has in place of a hash.
func (h Hash) IsZero() bool {
	return h.bytes == [MaxDigestBytes]byte{}
}

// Compare orders two hashes canonically by algorithm code, then digest bytes.
func (h Hash) Compare(other Hash) int {
	if h.alg != other.alg {
		if h.alg < other.alg {
			return -1
		}
		return 1
	}
	return bytes.Compare(h.rawBytes(), other.rawBytes())
}

// appendTagged appends the algorithm code followed by the raw digest bytes.
func (h Hash) appendTagged(out []byte) []byte {
	out = append(out, h.alg.Code())
	return append(out, h.rawBytes()...)
}

// Root is the root of a tree: the hash of its record. It is what a tree is
// known by.
//
// Written out, a root is a CIDv1 raw identifier: "bafkrei..." (59 characters)
// for a SHA-256 tree, or "bafkriq..." (110 characters) for a SHA3-512 tree.
type Root struct {
	hash Hash
}

// RootFromHash wraps hash as a tree root.
func RootFromHash(hash Hash) Root {
	return Root{hash: hash}
}

// RootOfRecord is the root of the tree whose record is record, hashed with alg.
func RootOfRecord(alg HashAlg, record []byte) Root {
	return Root{hash: HashOf(alg, record)}
}

// ParseRoot reads a root from its CID text. Only the one canonical spelling
// for a supported hash algorithm (sha2-256 or sha3-512) is accepted.
func ParseRoot(text string) (Root, error) {
	hash, err := ParseCID(text)
	if err != nil {
		return Root{}, err
	}
	return Root{hash: hash}, nil
}

// Hash is the hash that the root is.
func (r Root) Hash() Hash {
	return r.hash
}

// Alg is the hash algorithm used by this tree.
func (r Root) Alg() HashAlg {
	return r.hash.Alg()
}

// String is the root as canonical CIDv1 raw text.
func (r Root) String() string {
	return r.hash.CID()
}
