package scionic

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha3"
	"encoding"
	"fmt"
	"strings"
)

const (
	bech32Alphabet = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	bech32Const    = uint32(1)
	hexAlphabet    = "0123456789abcdef"

	// RootHRP is the Nostr-native Bech32 human-readable prefix for Scionic
	// Merkle tree roots ("nsci1...").
	RootHRP = "nsci"

	// RootVersion is the binary version byte at the start of every root's
	// Bech32 payload ([RootVersion, alg.Code(), digest...]).
	RootVersion byte = 0x01

	// MaxDigestBytes is the largest digest length of any supported hash
	// algorithm (SHA3-512: 64 bytes).
	MaxDigestBytes = 64
)

var bech32Gen = [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}

var bech32Rev = [128]int8{
	-1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1,
	-1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1,
	-1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1,
	15, -1, 10, 17, 21, 20, 26, 30, 7, 5, -1, -1, -1, -1, -1, -1,
	-1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1,
	-1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1,
	-1, 29, -1, 24, 13, 25, 9, 8, 23, -1, 18, 22, 31, 27, 19, -1,
	1, 0, 3, 16, 11, 28, 12, 14, 6, 4, 2, -1, -1, -1, -1, -1,
}

// HashAlg is the hash algorithm used throughout a Scionic Merkle tree.
//
// Values are the permanent algorithm codes (0x12 for SHA-256, 0x14 for
// SHA3-512), so every root self-describes the hash algorithm used for the
// entire tree — chunks, classic list Merkle trees, file/folder owner hashes,
// and the record root.
type HashAlg uint8

const (
	// HashAlgSHA256 is SHA-256 (code 0x12, 32-byte digest). Standard default.
	HashAlgSHA256 HashAlg = 0x12
	// HashAlgSHA3_512 is SHA3-512 (code 0x14, 64-byte digest, NIST Category 5 post-quantum backup).
	HashAlgSHA3_512 HashAlg = 0x14
)

// HashAlgFromCode reads a supported algorithm code.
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

// ParseHashAlg reads a canonical algorithm name ("sha2-256" or "sha3-512").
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

// Code is the permanent algorithm code (0x12 for SHA-256, 0x14 for SHA3-512).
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

// MarshalText writes the canonical algorithm name ("sha2-256" or "sha3-512").
func (a HashAlg) MarshalText() ([]byte, error) {
	if !a.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	return []byte(a.Name()), nil
}

// UnmarshalText reads a canonical algorithm name ("sha2-256" or "sha3-512").
func (a *HashAlg) UnmarshalText(text []byte) error {
	parsed, err := ParseHashAlg(string(text))
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

// Name is the canonical algorithm name ("sha2-256" or "sha3-512").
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

// String is the canonical algorithm name for supported algorithms.
func (a HashAlg) String() string {
	if name := a.Name(); name != "" {
		return name
	}
	return fmt.Sprintf("HashAlg(0x%02x)", uint8(a))
}

func bech32PolymodStep(chk uint32, value byte) uint32 {
	top := chk >> 25
	chk = ((chk & 0x01ff_ffff) << 5) ^ uint32(value)
	for i, gen := range bech32Gen {
		if (top>>i)&1 != 0 {
			chk ^= gen
		}
	}
	return chk
}

func bech32HRPExpandPolymod(hrp string) uint32 {
	chk := uint32(1)
	for at := 0; at < len(hrp); at++ {
		chk = bech32PolymodStep(chk, hrp[at]>>5)
	}
	chk = bech32PolymodStep(chk, 0)
	for at := 0; at < len(hrp); at++ {
		chk = bech32PolymodStep(chk, hrp[at]&0x1f)
	}
	return chk
}

// bech32Encode writes canonical lowercase Bech32 (BIP-173 / Nostr NIP-19,
// const = 1, no 90-character cap) over 8-bit data converted MSB-first to 5-bit
// groups with zero right padding.
func bech32Encode(hrp string, data []byte) string {
	dataChars := (len(data)*8 + 4) / 5
	var output strings.Builder
	output.Grow(len(hrp) + 1 + dataChars + 6)
	output.WriteString(hrp)
	output.WriteByte('1')
	chk := bech32HRPExpandPolymod(hrp)
	var accumulator uint32
	var bits uint
	for _, value := range data {
		accumulator = accumulator<<8 | uint32(value)
		bits += 8
		for bits >= 5 {
			bits -= 5
			group := byte((accumulator >> bits) & 0x1f)
			chk = bech32PolymodStep(chk, group)
			output.WriteByte(bech32Alphabet[group])
		}
	}
	if bits != 0 {
		group := byte((accumulator << (5 - bits)) & 0x1f)
		chk = bech32PolymodStep(chk, group)
		output.WriteByte(bech32Alphabet[group])
	}
	for range 6 {
		chk = bech32PolymodStep(chk, 0)
	}
	polymod := chk ^ bech32Const
	for i := range 6 {
		group := byte((polymod >> (5 * (5 - i))) & 0x1f)
		output.WriteByte(bech32Alphabet[group])
	}
	return output.String()
}

// bech32DecodeLower reads canonical lowercase Bech32 (BIP-173 / Nostr NIP-19,
// const = 1, no 90-character cap) for expectedHRP. Uppercase or mixed-case
// input, wrong HRP, invalid checksum, non-alphabet characters, or non-zero
// leftover 5-to-8 padding bits are refused.
func bech32DecodeLower(expectedHRP, input string) ([]byte, error) {
	rest, found := strings.CutPrefix(input, expectedHRP)
	if !found {
		return nil, &Error{kind: kindInvalidBech32}
	}
	rest, found = strings.CutPrefix(rest, "1")
	if !found || len(rest) < 6 {
		return nil, &Error{kind: kindInvalidBech32}
	}
	dataLen := len(rest) - 6
	chk := bech32HRPExpandPolymod(expectedHRP)
	output := make([]byte, 0, dataLen*5/8)
	var accumulator uint32
	var bits uint
	for idx := 0; idx < len(rest); idx++ {
		letter := rest[idx]
		if letter >= 128 {
			return nil, &Error{kind: kindInvalidBech32}
		}
		mapped := bech32Rev[letter]
		if mapped < 0 {
			return nil, &Error{kind: kindInvalidBech32}
		}
		value := byte(mapped)
		chk = bech32PolymodStep(chk, value)
		if idx < dataLen {
			accumulator = accumulator<<5 | uint32(value)
			bits += 5
			if bits >= 8 {
				bits -= 8
				output = append(output, byte((accumulator>>bits)&0xff))
				if bits == 0 {
					accumulator = 0
				} else {
					accumulator &= 1<<bits - 1
				}
			}
		}
	}
	if chk != bech32Const || bits >= 5 || (bits != 0 && accumulator != 0) {
		return nil, &Error{kind: kindInvalidBech32}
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

// MarshalText writes the digest as canonical lowercase hex (64 chars for
// SHA-256, 128 chars for SHA3-512). An unset or invalid hash is an error.
func (h Hash) MarshalText() ([]byte, error) {
	if !h.alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	return []byte(h.Hex()), nil
}

// UnmarshalText reads a digest from canonical lowercase hex (64 chars for
// SHA-256, 128 chars for SHA3-512).
func (h *Hash) UnmarshalText(text []byte) error {
	var alg HashAlg
	switch len(text) {
	case 64:
		alg = HashAlgSHA256
	case 128:
		alg = HashAlgSHA3_512
	default:
		return &Error{kind: kindInvalidHex}
	}
	parsed, err := HashFromHex(alg, string(text))
	if err != nil {
		return err
	}
	*h = parsed
	return nil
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
// Written out, a root is a Nostr-native Bech32 identifier with HRP "nsci"
// encoding [RootVersion, alg.Code(), digest...]: "nsci1qyf..." (66 characters)
// for a SHA-256 tree, or "nsci1qy2..." (117 characters) for a SHA3-512 tree.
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

// ParseRoot reads a root from its canonical Nostr-native Bech32 text
// ("nsci1..."). Only canonical lowercase Bech32 (66 characters for SHA-256,
// 117 characters for SHA3-512) with version 0x01 and a supported hash
// algorithm is accepted.
func ParseRoot(text string) (Root, error) {
	notARoot := func() error {
		detail := first128(text)
		if strings.Contains(strings.ToLower(text), "nsec1") {
			detail = "<redacted nsec>"
		}
		return &Error{kind: kindInvalidRoot, Detail: detail}
	}
	if len(text) != 66 && len(text) != 117 {
		return Root{}, notARoot()
	}
	payload, err := bech32DecodeLower(RootHRP, text)
	if err != nil {
		return Root{}, notARoot()
	}
	root, err := ParseRootBytes(payload)
	if err != nil {
		return Root{}, notARoot()
	}
	if root.String() != text {
		return Root{}, notARoot()
	}
	return root, nil
}

// ParseRootBytes reads a root from its canonical binary representation:
// [RootVersion, alg.Code(), digest...] (34 bytes for SHA-256, 66 bytes for
// SHA3-512).
func ParseRootBytes(raw []byte) (Root, error) {
	notRoot := invalid("not a supported binary root identifier")
	if len(raw) < 2 || raw[0] != RootVersion {
		return Root{}, notRoot
	}
	alg, ok := HashAlgFromCode(raw[1])
	if !ok {
		return Root{}, notRoot
	}
	if len(raw) != 2+alg.DigestLen() {
		return Root{}, notRoot
	}
	hash, err := HashFromSlice(alg, raw[2:])
	if err != nil {
		return Root{}, notRoot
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

// Bytes is the root as canonical binary bytes: [RootVersion, alg.Code(),
// digest...] (34 bytes for SHA-256, 66 bytes for SHA3-512). An unset or
// invalid root returns an error.
func (r Root) Bytes() ([]byte, error) {
	if !r.hash.alg.Valid() {
		return nil, invalid("an unknown hash algorithm")
	}
	n := r.hash.alg.DigestLen()
	out := make([]byte, 2+n)
	out[0] = RootVersion
	out[1] = r.hash.alg.Code()
	copy(out[2:], r.hash.bytes[:n])
	return out, nil
}

// String is the root as canonical Nostr-native Bech32 text ("nsci1..."). An
// unset or invalid root returns "<invalid root>".
func (r Root) String() string {
	raw, err := r.Bytes()
	if err != nil {
		return "<invalid root>"
	}
	return bech32Encode(RootHRP, raw)
}

// MarshalText writes the root as canonical Nostr-native Bech32 text
// ("nsci1..."). An unset or invalid root returns an error.
func (r Root) MarshalText() ([]byte, error) {
	raw, err := r.Bytes()
	if err != nil {
		return nil, err
	}
	return []byte(bech32Encode(RootHRP, raw)), nil
}

// UnmarshalText reads a root from its canonical Nostr-native Bech32 text.
func (r *Root) UnmarshalText(text []byte) error {
	parsed, err := ParseRoot(string(text))
	if err != nil {
		return err
	}
	*r = parsed
	return nil
}

var (
	_ encoding.TextMarshaler   = HashAlg(0)
	_ encoding.TextUnmarshaler = (*HashAlg)(nil)
	_ encoding.TextMarshaler   = Hash{}
	_ encoding.TextUnmarshaler = (*Hash)(nil)
	_ encoding.TextMarshaler   = Root{}
	_ encoding.TextUnmarshaler = (*Root)(nil)
)
