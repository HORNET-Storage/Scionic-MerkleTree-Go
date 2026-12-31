package scionic

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestBech32MatchesBIP173AndNIP19AndRoundtripsAtEveryLength(t *testing.T) {
	// BIP-173 empty-data vector.
	if got := bech32Encode("a", nil); got != "a12uel5l" {
		t.Fatalf("bech32 empty vector = %q", got)
	}
	if back, err := bech32DecodeLower("a", "a12uel5l"); err != nil || len(back) != 0 {
		t.Fatalf("bech32 empty decode = %x (%v)", back, err)
	}
	// Official Nostr NIP-19 npub vector.
	pubkey := mustHex(t, "3bf0c63fcb93463407af97a5e5ee64fa883d107ef9e558472c4eb9aaaefa459d")
	const nip19Npub = "npub180cvv07tjdrrgpa0j7j7tmnyl2yr6yr7l8j4s3evf6u64th6gkwsyjh6w6"
	if got := bech32Encode("npub", pubkey); got != nip19Npub {
		t.Fatalf("NIP-19 npub = %q, want %q", got, nip19Npub)
	}
	if back, err := bech32DecodeLower("npub", nip19Npub); err != nil || !bytes.Equal(back, pubkey) {
		t.Fatalf("NIP-19 decode = %x (%v)", back, err)
	}
	// Roundtrip at every length from 0 to 72 (exceeding BIP-173's 90-char cap).
	data := make([]byte, 72)
	for at := range data {
		data[at] = byte(at * 37 % 251)
	}
	for length := range data {
		text := bech32Encode(RootHRP, data[:length])
		back, err := bech32DecodeLower(RootHRP, text)
		if err != nil || !bytes.Equal(back, data[:length]) {
			t.Fatalf("length %d: %q read back as %x (%v)", length, text, back, err)
		}
	}
}

func TestBech32RefusesCaseErrorsBadChecksumWrongHRPAndLeftoverBits(t *testing.T) {
	encoded := bech32Encode("nsci", []byte{0x01, 0x12, 0xab, 0xcd})
	flipLast := []byte(encoded)
	if flipLast[len(flipLast)-1] == 'q' {
		flipLast[len(flipLast)-1] = 'p'
	} else {
		flipLast[len(flipLast)-1] = 'q'
	}
	for _, bad := range []string{
		"",
		"nsci1",
		"nsci1qqqqq",
		strings.ToUpper(encoded),
		"Nsci" + encoded[4:],
		string(flipLast),
		bech32Encode("npub", []byte{0x01, 0x12, 0xab, 0xcd}),
		encoded + "=",
		encoded + "q",
		encoded[:len(encoded)-1],
		"nsci1b" + encoded[5:], // 'b' is not in the Bech32 alphabet
	} {
		if _, err := bech32DecodeLower("nsci", bad); !errors.Is(err, ErrInvalidBech32) {
			t.Errorf("bech32DecodeLower(%q) = %v, want ErrInvalidBech32", bad, err)
		}
	}
	// Non-zero trailing 5-to-8 padding bits with a valid checksum must be refused.
	// 1 byte (0x66) encodes to 2 five-bit groups: 01100 (12='v') and 11000 (24='c');
	// setting the low pad bit gives 11001 (25='e').
	var groups = []byte{12, 25}
	chk := bech32HRPExpandPolymod("nsci")
	var sb strings.Builder
	sb.WriteString("nsci1")
	for _, g := range groups {
		chk = bech32PolymodStep(chk, g)
		sb.WriteByte(bech32Alphabet[g])
	}
	for range 6 {
		chk = bech32PolymodStep(chk, 0)
	}
	polymod := chk ^ bech32Const
	for i := range 6 {
		sb.WriteByte(bech32Alphabet[(polymod>>(5*(5-i)))&0x1f])
	}
	if _, err := bech32DecodeLower("nsci", sb.String()); !errors.Is(err, ErrInvalidBech32) {
		t.Fatalf("non-zero padding bits were accepted: %v", err)
	}
}

func TestHexReadsBackWhatItWritesAndRefusesTheRest(t *testing.T) {
	data := []byte{0x00, 0x01, 0x7f, 0x80, 0xab, 0xff}
	text := hexLower(data)
	if text != "00017f80abff" {
		t.Fatal(text)
	}
	back := make([]byte, 6)
	if err := hexLowerDecode(text, back); err != nil || !bytes.Equal(back, data) {
		t.Fatalf("%x %v", back, err)
	}
	for _, other := range []string{"00017F80ABFF", "00017f80abf", "00017f80abfff", "00017f80abfg"} {
		if err := hexLowerDecode(other, back); err == nil {
			t.Errorf("%q was read", other)
		}
	}
}

func TestHashAlgPropertiesAndParsing(t *testing.T) {
	if HashAlgSHA256.Code() != 0x12 || !HashAlgSHA256.Valid() ||
		HashAlgSHA256.DigestLen() != 32 || HashAlgSHA256.ListItemBytes() != 36 ||
		HashAlgSHA256.MinEntryBytes() != 46 || HashAlgSHA256.MaxEntryBytes() != 35_244 ||
		HashAlgSHA256.RecordFixedBytes() != 67 || HashAlgSHA256.MaxRecordBytes() != 35_013 ||
		HashAlgSHA256.Name() != "sha2-256" ||
		HashAlgSHA256.String() != "sha2-256" {
		t.Fatal("SHA-256 algorithm constants are wrong")
	}
	if HashAlgSHA3_512.Code() != 0x14 || !HashAlgSHA3_512.Valid() ||
		HashAlgSHA3_512.DigestLen() != 64 || HashAlgSHA3_512.ListItemBytes() != 68 ||
		HashAlgSHA3_512.MinEntryBytes() != 78 || HashAlgSHA3_512.MaxEntryBytes() != 35_276 ||
		HashAlgSHA3_512.RecordFixedBytes() != 99 || HashAlgSHA3_512.MaxRecordBytes() != 35_045 ||
		HashAlgSHA3_512.Name() != "sha3-512" ||
		HashAlgSHA3_512.String() != "sha3-512" {
		t.Fatal("SHA3-512 algorithm constants are wrong")
	}
	if MaxDigestBytes != 64 || MaxListItemBytes != 68 || MaxRecordBytes != 35_045 || MaxEntryBytes != 35_276 {
		t.Fatal("max size constants are wrong")
	}
	for _, alg := range []HashAlg{HashAlgSHA256, HashAlgSHA3_512} {
		if got, ok := HashAlgFromCode(alg.Code()); !ok || got != alg {
			t.Fatalf("HashAlgFromCode(%#x) = %v, %v", alg.Code(), got, ok)
		}
		if got, err := ParseHashAlg(alg.Name()); err != nil || got != alg {
			t.Fatalf("ParseHashAlg(%q) = %v, %v", alg.Name(), got, err)
		}
	}
	// Unsupported algorithm codes (including SHA2-512 0x13, SHA3-256 0x16, BLAKE3 0x1e) are refused.
	for _, code := range []byte{0x00, 0x11, 0x13, 0x15, 0x16, 0x1e, 0xff} {
		if _, ok := HashAlgFromCode(code); ok {
			t.Fatalf("code %#x was accepted", code)
		}
		bad := HashAlg(code)
		if bad.Valid() || bad.DigestLen() != 0 || bad.ListItemBytes() != 0 || bad.Name() != "" {
			t.Fatalf("invalid alg %#x reported valid properties", code)
		}
	}
	for _, name := range []string{"", "SHA-256", "sha-256", "sha256", "sha2-512", "sha3-256", "blake3", "SHA3-512", "sha2-256 "} {
		if _, err := ParseHashAlg(name); !errors.Is(err, ErrInvalidData) {
			t.Fatalf("name %q was accepted: %v", name, err)
		}
	}
}

func TestAHashIsTheSHA256OfTheBytes(t *testing.T) {
	if got := SHA256([]byte("abc")).Hex(); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(got)
	}
	if got := HashOf(HashAlgSHA256, nil).Hex(); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatal(got)
	}
	hash := SHA256([]byte("abc"))
	if hash.Alg() != HashAlgSHA256 || hash.DigestLen() != 32 || hash.IsZero() {
		t.Fatal(hash.Alg(), hash.DigestLen(), hash.IsZero())
	}
	if back, err := HashFromHex(HashAlgSHA256, hash.Hex()); err != nil || back != hash {
		t.Fatal(back, err)
	}
	if _, err := HashFromHex(HashAlgSHA256, strings.ToUpper(hash.Hex())); err == nil {
		t.Fatal("upper case was read")
	}
	if _, err := HashFromHex(HashAlgSHA256, hash.Hex()[:63]); err == nil {
		t.Fatal("63 digits were read")
	}
	if _, err := HashFromSlice(HashAlgSHA256, make([]byte, 31)); err == nil {
		t.Fatal("31 bytes were read")
	}
	if _, err := HashFromSlice(HashAlgSHA256, make([]byte, 64)); err == nil {
		t.Fatal("64 bytes were read as SHA-256")
	}
	// Bytes() returns a copy that does not mutate the Hash.
	raw := hash.Bytes()
	raw[0] ^= 0xff
	if hash.Bytes()[0] == raw[0] {
		t.Fatal("mutating Bytes() mutated the Hash")
	}
}

func TestAHashIsTheSHA3_512OfTheBytes(t *testing.T) {
	// Standard NIST FIPS 202 SHA3-512 test vectors.
	if got := SHA3_512([]byte("abc")).Hex(); got != "b751850b1a57168a5693cd924b6b096e08f621827444f70d884f5d0240d2712e10e116e9192af3c91a7ec57647e3934057340b4cf408d5a56592f8274eec53f0" {
		t.Fatal(got)
	}
	if got := HashOf(HashAlgSHA3_512, nil).Hex(); got != "a69f73cca23a9ac5c8b567dc185a756e97c982164fe25859e0d1dcc1475c80a615b2123af1f5f94c11e3e9402c3ac558f500199d95b6d3e301758586281dcd26" {
		t.Fatal(got)
	}
	hash := SHA3_512([]byte("abc"))
	if hash.Alg() != HashAlgSHA3_512 || hash.DigestLen() != 64 || hash.IsZero() {
		t.Fatal(hash.Alg(), hash.DigestLen(), hash.IsZero())
	}
	if back, err := HashFromHex(HashAlgSHA3_512, hash.Hex()); err != nil || back != hash {
		t.Fatal(back, err)
	}
	if back, err := HashFromSlice(HashAlgSHA3_512, hash.Bytes()); err != nil || back != hash {
		t.Fatal(back, err)
	}
	if _, err := HashFromHex(HashAlgSHA3_512, strings.ToUpper(hash.Hex())); err == nil {
		t.Fatal("upper case SHA3-512 hex was read")
	}
	if _, err := HashFromHex(HashAlgSHA3_512, hash.Hex()[:127]); err == nil {
		t.Fatal("127 digits were read as SHA3-512")
	}
	if _, err := HashFromHex(HashAlgSHA3_512, SHA256([]byte("abc")).Hex()); err == nil {
		t.Fatal("SHA-256 hex was read as SHA3-512")
	}
	if _, err := HashFromSlice(HashAlgSHA3_512, make([]byte, 32)); err == nil {
		t.Fatal("32 bytes were read as SHA3-512")
	}
	if _, err := HashFromSlice(HashAlgSHA3_512, make([]byte, 63)); err == nil {
		t.Fatal("63 bytes were read as SHA3-512")
	}
	if _, err := HashFromSlice(HashAlgSHA3_512, make([]byte, 65)); err == nil {
		t.Fatal("65 bytes were read as SHA3-512")
	}
	if _, err := HashFromSlice(HashAlg(0x13), make([]byte, 64)); err == nil {
		t.Fatal("unsupported algorithm was accepted by HashFromSlice")
	}
	if _, err := HashFromHex(HashAlg(0x1e), SHA256([]byte("abc")).Hex()); err == nil {
		t.Fatal("unsupported algorithm was accepted by HashFromHex")
	}
	// Zero hashes are algorithm-tagged and distinct.
	z256, z512 := ZeroHash(HashAlgSHA256), ZeroHash(HashAlgSHA3_512)
	if !z256.IsZero() || !z512.IsZero() || z256 == z512 || z256.Compare(z512) >= 0 {
		t.Fatal("zero hashes are not distinct and ordered by algorithm")
	}
	if z256.Compare(SHA256([]byte("abc"))) >= 0 || z512.Compare(hash) >= 0 {
		t.Fatal("zero hash did not sort before non-zero hash of the same algorithm")
	}
}

func TestARootIsWrittenAsNsciBech32ForSHA256(t *testing.T) {
	root := RootOfRecord(HashAlgSHA256, []byte("abc"))
	text := root.String()
	if !strings.HasPrefix(text, "nsci1qyf") || len(text) != 66 {
		t.Fatalf("SHA-256 root is %q (len %d)", text, len(text))
	}
	if root.Alg() != HashAlgSHA256 {
		t.Fatal(root.Alg())
	}
	raw, err := root.Bytes()
	if err != nil || len(raw) != 34 || raw[0] != RootVersion || raw[1] != 0x12 || !bytes.Equal(raw[2:], root.Hash().Bytes()) {
		t.Fatalf("Bytes = %x (%v)", raw, err)
	}
	if back, err := ParseRootBytes(raw); err != nil || back != root {
		t.Fatal(back, err)
	}
	if back, err := ParseRoot(text); err != nil || back != root {
		t.Fatal(back, err)
	}
}

func TestASHA3_512RootIsWrittenAsNsciBech32(t *testing.T) {
	root := RootOfRecord(HashAlgSHA3_512, []byte("abc"))
	text := root.String()
	if !strings.HasPrefix(text, "nsci1qy2") || len(text) != 117 {
		t.Fatalf("SHA3-512 root is %q (len %d)", text, len(text))
	}
	if root.Alg() != HashAlgSHA3_512 {
		t.Fatal(root.Alg())
	}
	raw, err := root.Bytes()
	if err != nil || len(raw) != 66 || raw[0] != RootVersion || raw[1] != 0x14 || !bytes.Equal(raw[2:], root.Hash().Bytes()) {
		t.Fatalf("Bytes = %x (%v)", raw, err)
	}
	if back, err := ParseRootBytes(raw); err != nil || back != root {
		t.Fatal(back, err)
	}
	if back, err := ParseRoot(text); err != nil || back != root {
		t.Fatal(back, err)
	}
}

func TestOnlyTheOneSpellingOfARootIsRead(t *testing.T) {
	sha256Root := RootOfRecord(HashAlgSHA256, []byte("abc"))
	sha256Text := sha256Root.String()
	sha3Root := RootOfRecord(HashAlgSHA3_512, []byte("abc"))
	sha3Text := sha3Root.String()
	flipLast := func(s string) string {
		b := []byte(s)
		if b[len(b)-1] == 'q' {
			b[len(b)-1] = 'p'
		} else {
			b[len(b)-1] = 'q'
		}
		return string(b)
	}
	sha2Bytes, err := sha256Root.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	others := []string{
		strings.ToUpper(sha256Text),
		sha256Text[1:],
		sha256Text[:65],
		sha256Text + "q",
		flipLast(sha256Text),
		sha256Text + "=",
		" " + sha256Text,
		sha256Text + "\n",
		sha256Text + "\x00",
		"bafkreif2pall7dybz7vecqka3zo24irdwabwdi4wc55jznaq75q7eaavvu",
		"bafkqaaa",
		"QmYwAPJzv5CZsnAzt8auVZRn5W2mN4q8G5n6kM5q9c7x1a",
		"npub10elfcs4fr0l0r8af98jlmgdh9c8tcxjvz9qkw038js35mp4dma8qzvjptg",
		bech32Encode("npub", sha2Bytes),
		bech32Encode(RootHRP, append([]byte{0x00, 0x12}, make([]byte, 32)...)), // version 0
		bech32Encode(RootHRP, append([]byte{0x02, 0x12}, make([]byte, 32)...)), // version 2
		bech32Encode(RootHRP, append([]byte{0x01, 0x13}, make([]byte, 64)...)), // sha2-512
		bech32Encode(RootHRP, append([]byte{0x01, 0x1e}, make([]byte, 32)...)), // blake3
		bech32Encode(RootHRP, append([]byte{0x01, 0x12}, make([]byte, 64)...)), // sha2-256 with 64 bytes
		bech32Encode(RootHRP, append([]byte{0x01, 0x14}, make([]byte, 32)...)), // sha3-512 with 32 bytes
		strings.ToUpper(sha3Text),
		sha3Text[1:],
		sha3Text[:116],
		sha3Text + "q",
		flipLast(sha3Text),
		sha3Text + "=",
		"",
	}
	// A 117-char root error keeps the full root (truncated only past 128 chars).
	var told *Error
	if _, err := ParseRoot(strings.ToUpper(sha3Text)); !errors.Is(err, ErrInvalidRoot) || !errors.As(err, &told) || told.Detail != strings.ToUpper(sha3Text) {
		t.Fatalf("SHA3-512 invalid root error was truncated too early: %v", err)
	}
	if _, err := ParseRoot(strings.Repeat("n", 200)); !errors.Is(err, ErrInvalidRoot) || !errors.As(err, &told) || len(told.Detail) != 128 {
		t.Fatalf("long invalid root was not cut to 128 chars: %v (len %d)", err, len(told.Detail))
	}
	// Accidentally pasting a Nostr private key must never echo it into the error text.
	for _, fakeNsec := range []string{
		"nsec1k4fjezmzu47jcg2rqdmzgexl6xvflmtgg3h394lntekatqe5puqssanuuq",
		"NSEC1K4FJEZMZU47JCG2RQDMZGEXL6XVFLMTGG3H394LNTEKATQE5PUQSSANUUQ",
	} {
		_, err := ParseRoot(fakeNsec)
		if !errors.Is(err, ErrInvalidRoot) {
			t.Fatalf("ParseRoot(%q) = %v, want ErrInvalidRoot", fakeNsec, err)
		}
		msg := err.Error()
		if strings.Contains(strings.ToLower(msg), "k4fjezmzu") {
			t.Fatalf("secret leaked in error: %s", msg)
		}
		if !strings.Contains(msg, "<redacted nsec>") {
			t.Fatalf("unexpected error: %s", msg)
		}
	}
	for _, other := range others {
		if _, err := ParseRoot(other); err == nil {
			t.Errorf("%q was read as a root", other)
		}
	}
	// Malformed binary roots are refused strictly.
	wrongVersion := slices.Clone(sha2Bytes)
	wrongVersion[0] = 0x02
	wrongAlg := slices.Clone(sha2Bytes)
	wrongAlg[1] = 0x13 // sha2-512
	for _, bad := range [][]byte{
		nil,
		sha2Bytes[:33],
		append(slices.Clone(sha2Bytes), 0),
		wrongVersion,
		wrongAlg,
		{0x01, 0x12},
		append([]byte{0x01, 0x12}, make([]byte, 64)...),
		append([]byte{0x01, 0x14}, make([]byte, 32)...),
	} {
		if _, err := ParseRootBytes(bad); !errors.Is(err, ErrInvalidData) {
			t.Errorf("ParseRootBytes(%x) = %v, want ErrInvalidData", bad, err)
		}
	}
}

func TestZeroValueRootNeverEmitsValidRootAndTextMarshalingRoundtrips(t *testing.T) {
	// Unset Root{} and Hash{} must never emit a valid root or serialize silently.
	var zeroRoot Root
	if got := zeroRoot.String(); got != "<invalid root>" {
		t.Fatalf("zero Root.String() = %q", got)
	}
	if _, err := ParseRoot(zeroRoot.String()); !errors.Is(err, ErrInvalidRoot) {
		t.Fatalf("ParseRoot(zeroRoot.String()) = %v", err)
	}
	if _, err := zeroRoot.Bytes(); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("zero Root.Bytes() = %v", err)
	}
	if _, err := zeroRoot.MarshalText(); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("zero Root.MarshalText() = %v", err)
	}
	var zeroHash Hash
	if !zeroHash.IsZero() {
		t.Fatal("zero Hash.IsZero() must be true")
	}
	if _, err := zeroHash.MarshalText(); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("zero Hash.MarshalText() = %v", err)
	}
	if _, err := HashAlg(0).MarshalText(); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("HashAlg(0).MarshalText() = %v", err)
	}

	// Root, Hash, HashAlg TextMarshaler / TextUnmarshaler and JSON roundtrip.
	for _, alg := range []HashAlg{HashAlgSHA256, HashAlgSHA3_512} {
		rawAlg, err := json.Marshal(alg)
		if err != nil || string(rawAlg) != `"`+alg.Name()+`"` {
			t.Fatalf("json.Marshal(%v) = %s (%v)", alg, rawAlg, err)
		}
		var backAlg HashAlg
		if err := json.Unmarshal(rawAlg, &backAlg); err != nil || backAlg != alg {
			t.Fatalf("json.Unmarshal(%s) = %v (%v)", rawAlg, backAlg, err)
		}

		hash := HashOf(alg, []byte("abc"))
		rawHash, err := json.Marshal(hash)
		if err != nil || string(rawHash) != `"`+hash.Hex()+`"` {
			t.Fatalf("json.Marshal(%v) = %s (%v)", hash, rawHash, err)
		}
		var backHash Hash
		if err := json.Unmarshal(rawHash, &backHash); err != nil || backHash != hash {
			t.Fatalf("json.Unmarshal(%s) = %v (%v)", rawHash, backHash, err)
		}

		root := RootOfRecord(alg, []byte("abc"))
		rawRoot, err := json.Marshal(root)
		if err != nil || string(rawRoot) != `"`+root.String()+`"` {
			t.Fatalf("json.Marshal(%v) = %s (%v)", root, rawRoot, err)
		}
		var backRoot Root
		if err := json.Unmarshal(rawRoot, &backRoot); err != nil || backRoot != root {
			t.Fatalf("json.Unmarshal(%s) = %v (%v)", rawRoot, backRoot, err)
		}
	}

	// Unmarshal errors on bad hex / bad alg / bad root.
	var h Hash
	for _, bad := range []string{`""`, `"abcd"`, `"` + strings.ToUpper(SHA256([]byte("a")).Hex()) + `"`} {
		if err := json.Unmarshal([]byte(bad), &h); err == nil {
			t.Errorf("json.Unmarshal(%s) into Hash succeeded", bad)
		}
	}
	var a HashAlg
	if err := json.Unmarshal([]byte(`"blake3"`), &a); err == nil {
		t.Fatal("json.Unmarshal blake3 into HashAlg succeeded")
	}
	var r Root
	for _, bad := range []string{`"bafkqaaa"`, `"bafkreif2pall7dybz7vecqka3zo24irdwabwdi4wc55jznaq75q7eaavvu"`, `""`} {
		if err := json.Unmarshal([]byte(bad), &r); err == nil {
			t.Fatalf("json.Unmarshal(%s) into Root succeeded", bad)
		}
	}

	// Go 1.24+ encoding/json omitzero omits unset Hash and unset Root cleanly.
	type optional struct {
		Root Root `json:"root,omitzero"`
		Hash Hash `json:"hash,omitzero"`
	}
	encoded, err := json.Marshal(optional{})
	if err != nil || string(encoded) != "{}" {
		t.Fatalf("omitzero marshal = %s (%v)", encoded, err)
	}
}
