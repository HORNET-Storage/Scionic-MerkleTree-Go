package scionic

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestBase32ReadsBackWhatItWritesAtEveryLength(t *testing.T) {
	data := make([]byte, 72)
	for at := range data {
		data[at] = byte(at * 37 % 251)
	}
	for length := range data {
		text := base32Lower(data[:length])
		back, err := base32LowerDecode(text)
		if err != nil || !bytes.Equal(back, data[:length]) {
			t.Fatalf("length %d: %q read back as %x (%v)", length, text, back, err)
		}
	}
	if got := base32Lower([]byte("foobar")); got != "mzxw6ytboi" {
		t.Fatalf("foobar is %q", got)
	}
}

func TestBase32RefusesOtherLettersAndLeftoverBits(t *testing.T) {
	for _, text := range []string{"MZXW6", "mzxw1", "mzxw=", "mz xw", "mzxw6ytbo1"} {
		if _, err := base32LowerDecode(text); err == nil {
			t.Errorf("%q was read", text)
		}
	}
	// "my" is one byte and two bits that are zero; "mz" leaves a bit set.
	if back, err := base32LowerDecode("my"); err != nil || !bytes.Equal(back, []byte{0x66}) {
		t.Fatalf("my: %x %v", back, err)
	}
	if _, err := base32LowerDecode("mz"); err == nil {
		t.Fatal("mz was read")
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
		HashAlgSHA256.CIDPrefix() != ([4]byte{0x01, 0x55, 0x12, 0x20}) || HashAlgSHA256.Name() != "sha2-256" ||
		HashAlgSHA256.String() != "sha2-256" {
		t.Fatal("SHA-256 algorithm constants are wrong")
	}
	if HashAlgSHA3_512.Code() != 0x14 || !HashAlgSHA3_512.Valid() ||
		HashAlgSHA3_512.DigestLen() != 64 || HashAlgSHA3_512.ListItemBytes() != 68 ||
		HashAlgSHA3_512.MinEntryBytes() != 78 || HashAlgSHA3_512.MaxEntryBytes() != 35_276 ||
		HashAlgSHA3_512.RecordFixedBytes() != 99 || HashAlgSHA3_512.MaxRecordBytes() != 35_045 ||
		HashAlgSHA3_512.CIDPrefix() != ([4]byte{0x01, 0x55, 0x14, 0x40}) || HashAlgSHA3_512.Name() != "sha3-512" ||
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
	// Unsupported multihash codes (including SHA2-512 0x13, SHA3-256 0x16, BLAKE3 0x1e) are refused.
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

func TestARootIsWrittenAsACIDThatBeginsBafkrei(t *testing.T) {
	root := RootOfRecord(HashAlgSHA256, []byte("abc"))
	text := root.String()
	// The CID of the raw bytes "abc", as other tools write it.
	if text != "bafkreif2pall7dybz7vecqka3zo24irdwabwdi4wc55jznaq75q7eaavvu" || len(text) != 59 {
		t.Fatal(text)
	}
	if root.Alg() != HashAlgSHA256 || root.Hash().CID() != text {
		t.Fatal(root.Alg(), root.Hash().CID())
	}
	if back, err := ParseRoot(text); err != nil || back != root {
		t.Fatal(back, err)
	}
	if back, err := ParseCID(text); err != nil || back != root.Hash() {
		t.Fatal(back, err)
	}
}

func TestASHA3_512RootIsWrittenAsACIDThatBeginsBafkriq(t *testing.T) {
	root := RootOfRecord(HashAlgSHA3_512, []byte("abc"))
	text := root.String()
	if !strings.HasPrefix(text, "bafkriq") || len(text) != 110 {
		t.Fatalf("SHA3-512 CID is %q (len %d)", text, len(text))
	}
	if root.Alg() != HashAlgSHA3_512 || root.Hash().CID() != text {
		t.Fatal(root.Alg(), root.Hash().CID())
	}
	if back, err := ParseRoot(text); err != nil || back != root {
		t.Fatal(back, err)
	}
	if back, err := ParseCID(text); err != nil || back != root.Hash() {
		t.Fatal(back, err)
	}
}

func TestOnlyTheOneSpellingOfARootIsRead(t *testing.T) {
	sha256Text := RootOfRecord(HashAlgSHA256, []byte("abc")).String()
	sha3Text := RootOfRecord(HashAlgSHA3_512, []byte("abc")).String()
	others := []string{
		strings.ToUpper(sha256Text),
		sha256Text[1:],
		sha256Text[:58],
		sha256Text + "a",
		strings.Replace(sha256Text, "bafkrei", "bafirei", 1),
		strings.Replace(sha256Text, "bafkrei", "bafybei", 1),
		strings.Replace(sha256Text, "bafkrei", "bafkr4i", 1), // blake3 (0x1e)
		sha256Text + "=",
		strings.ToUpper(sha3Text),
		sha3Text[1:],
		sha3Text[:109],
		sha3Text + "a",
		strings.Replace(sha3Text, "bafkriq", "bafkrig", 1), // sha2-512 (0x13)
		strings.Replace(sha3Text, "bafkriq", "bafyriq", 1), // wrong codec
		sha3Text + "=",
		"",
	}
	// The last letter of a SHA-256 CID carries two bits that must be zero.
	last := byte('b')
	if sha256Text[len(sha256Text)-1] == 'b' {
		last = 'c'
	}
	others = append(others, sha256Text[:len(sha256Text)-1]+string(last))
	// The last letter of a SHA3-512 CID carries one bit that must be zero.
	last512 := byte('b')
	if sha3Text[len(sha3Text)-1] == 'b' {
		last512 = 'd'
	}
	others = append(others, sha3Text[:len(sha3Text)-1]+string(last512))
	// A 110-char CID error keeps the full CID (truncated only past 120 chars).
	var told *Error
	if _, err := ParseRoot(strings.ToUpper(sha3Text)); !errors.Is(err, ErrInvalidRoot) || !errors.As(err, &told) || told.Detail != strings.ToUpper(sha3Text) {
		t.Fatalf("SHA3-512 invalid root error was truncated too early: %v", err)
	}
	if _, err := ParseRoot(strings.Repeat("b", 200)); !errors.Is(err, ErrInvalidRoot) || !errors.As(err, &told) || len(told.Detail) != 120 {
		t.Fatalf("long invalid root was not cut to 120 chars: %v (len %d)", err, len(told.Detail))
	}
	for _, other := range others {
		if _, err := ParseRoot(other); err == nil {
			t.Errorf("%q was read as a root", other)
		}
		if _, err := ParseCID(other); err == nil {
			t.Errorf("%q was read as a CID", other)
		}
	}
}
