package scionic

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// corpusBytes is the generator that the shared vectors are made with: block
// k of the stream is SHA-256(seed + k), where k is 8 bytes, big-endian,
// counted from 0. The blocks are joined, and cut to the length.
func corpusBytes(seed string, length int) []byte {
	out := make([]byte, 0, length+sha256.Size)
	message := append([]byte(seed), make([]byte, 8)...)
	for block := uint64(0); len(out) < length; block++ {
		binary.BigEndian.PutUint64(message[len(seed):], block)
		digest := sha256.Sum256(message)
		out = append(out, digest[:]...)
	}
	return out[:length]
}

// readManifest reads one of the manifests under spec/, after holding its
// bytes to the SHA-256 that this library was written against. A manifest
// that changes has to be changed here too, on purpose.
//
// The manifest is read with the standard library's JSON reader, and not
// with code of the library that is under test. A field that the tests do
// not know is an error, so that nothing in a manifest goes unchecked.
func readManifest(t *testing.T, into any, wantSHA256 string, path ...string) {
	t.Helper()
	name := filepath.Join(append([]string{"spec"}, path...)...)
	content, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	if got := hex.EncodeToString(digest[:]); got != wantSHA256 {
		t.Fatalf("%s has the SHA-256 %s, and these tests were written against %s", name, got, wantSHA256)
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func mustHex(t *testing.T, text string) []byte {
	t.Helper()
	out, err := hex.DecodeString(text)
	if err != nil {
		t.Fatalf("%q is not hex: %v", text, err)
	}
	return out
}

func mustHash(t *testing.T, alg HashAlg, text string) Hash {
	t.Helper()
	hash, err := HashFromHex(alg, text)
	if err != nil {
		t.Fatalf("%q is not a %s hash: %v", text, alg, err)
	}
	return hash
}

// smallChunks splits into chunks of 16 bytes, so that small files have many
// chunks.
func smallChunks(t *testing.T) Chunking {
	t.Helper()
	chunking, err := FixedChunking(16)
	if err != nil {
		t.Fatal(err)
	}
	return chunking
}

func fixedIntakeOptions() IntakeOptions {
	return IntakeOptions{AllowFixedChunking: true}
}

func fixedVerifyOptions() VerifyOptions {
	return VerifyOptions{AllowFixedChunking: true}
}

func verifyFixed(store Store, root Root) (*Summary, error) {
	return VerifyWith(store, root, fixedVerifyOptions())
}

func intakeFixed(store Store, root Root) (*Intake, error) {
	return NewIntakeWith(store, root, fixedIntakeOptions())
}

func fetchFixed(store Store, root Root, peer Peer) (*Summary, error) {
	return FetchWith(store, root, peer, fixedIntakeOptions())
}

func importFixed(store Store, root Root, from io.Reader) (*Summary, error) {
	return ImportWith(store, root, from, fixedIntakeOptions())
}

func openRemoteFixed(peer Peer, root Root) (*Remote, error) {
	return OpenRemoteWith(peer, root, fixedIntakeOptions())
}

func chunksEqual(left, right [][]byte) bool {
	if len(left) != len(right) {
		return false
	}
	for at := range left {
		if !bytes.Equal(left[at], right[at]) {
			return false
		}
	}
	return true
}
