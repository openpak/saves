package blob

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
)

type trickleReader struct {
	data []byte
	pos  int
	step int
}

func (t *trickleReader) Read(p []byte) (int, error) {
	if t.pos >= len(t.data) {
		return 0, io.EOF
	}
	n := t.step
	if n > len(p) {
		n = len(p)
	}
	if n > len(t.data)-t.pos {
		n = len(t.data) - t.pos
	}
	copy(p, t.data[t.pos:t.pos+n])
	t.pos += n
	return n, nil
}

func testData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + 7) & 0xff)
	}
	return b
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func int64Ptr(v int64) *int64 { return &v }

func TestEncryptDecryptRoundTrips(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	kr := &KeyRing{Primary: key}
	blobKey := "acct/switch/0100000000010000/12/0/99"

	sizes := []int{0, 1, 13, EncChunkSize - 1, EncChunkSize, EncChunkSize + 1, 2 * EncChunkSize, 300000}
	for _, sz := range sizes {
		plain := testData(sz)
		er, err := NewEncryptReader(&trickleReader{data: plain, step: 777}, kr, blobKey)
		if err != nil {
			t.Fatalf("size %d: NewEncryptReader: %v", sz, err)
		}
		cipherBytes, err := io.ReadAll(&trickleReaderFromReader{r: er, step: 511})
		if err != nil {
			t.Fatalf("size %d: ReadAll encrypt: %v", sz, err)
		}
		res, err := er.Result()
		if err != nil {
			t.Fatalf("size %d: Result: %v", sz, err)
		}
		wantEncSize := EncryptedSize(int64(sz))
		if int64(len(cipherBytes)) != wantEncSize || res.CipherSize != wantEncSize {
			t.Fatalf("size %d: cipher len=%d result=%d want=%d", sz, len(cipherBytes), res.CipherSize, wantEncSize)
		}
		if res.PlainSize != int64(sz) || res.PlainSHA256 != sha256Hex(plain) || res.CipherSHA256 != sha256Hex(cipherBytes) {
			t.Fatalf("size %d: unexpected result %+v", sz, res)
		}
		if res.Scheme != EncSchemeV1 || res.KeyID != KeyID(key) {
			t.Fatalf("size %d: scheme=%q keyID=%q", sz, res.Scheme, res.KeyID)
		}

		exp := ExpectedIntegrity{
			EncScheme:    res.Scheme,
			PlainSize:    int64Ptr(res.PlainSize),
			PlainSHA256:  res.PlainSHA256,
			CipherSize:   int64Ptr(res.CipherSize),
			CipherSHA256: res.CipherSHA256,
		}
		dr, err := NewDecryptReader(&trickleReader{data: cipherBytes, step: 409}, kr, blobKey, exp)
		if err != nil {
			t.Fatalf("size %d: NewDecryptReader: %v", sz, err)
		}
		got, err := io.ReadAll(&trickleReaderFromReader{r: dr, step: 333})
		if err != nil {
			t.Fatalf("size %d: ReadAll decrypt: %v", sz, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: decrypted mismatch", sz)
		}
	}
}

type trickleReaderFromReader struct {
	r    io.Reader
	step int
}

func (t *trickleReaderFromReader) Read(p []byte) (int, error) {
	if len(p) > t.step {
		p = p[:t.step]
	}
	return t.r.Read(p)
}

func TestDecryptKeyRotationFallback(t *testing.T) {
	oldKey := bytes.Repeat([]byte{0x11}, 32)
	newKey := bytes.Repeat([]byte{0x22}, 32)
	blobKey := "acct/switch/title/1/0/1"
	plain := testData(70000)

	er, err := NewEncryptReader(bytes.NewReader(plain), &KeyRing{Primary: oldKey}, blobKey)
	if err != nil {
		t.Fatal(err)
	}
	cipherBytes, err := io.ReadAll(er)
	if err != nil {
		t.Fatal(err)
	}
	res, err := er.Result()
	if err != nil {
		t.Fatal(err)
	}

	rotatedKR := &KeyRing{Primary: newKey, Fallbacks: [][]byte{oldKey}}
	dr, err := NewDecryptReader(bytes.NewReader(cipherBytes), rotatedKR, blobKey, ExpectedIntegrity{
		EncScheme:    res.Scheme,
		PlainSize:    int64Ptr(res.PlainSize),
		PlainSHA256:  res.PlainSHA256,
		CipherSize:   int64Ptr(res.CipherSize),
		CipherSHA256: res.CipherSHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(dr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("fallback key decryption mismatch")
	}
}

func TestDecryptTamperVectors(t *testing.T) {
	key := bytes.Repeat([]byte{0x7a}, 32)
	wrongKey := bytes.Repeat([]byte{0x7b}, 32)
	kr := &KeyRing{Primary: key}
	blobKey := "acct/switch/title/1/0/1"
	plain := testData(2*EncChunkSize + 500)

	er, err := NewEncryptReader(bytes.NewReader(plain), kr, blobKey)
	if err != nil {
		t.Fatal(err)
	}
	cipherBytes, err := io.ReadAll(er)
	if err != nil {
		t.Fatal(err)
	}
	res, err := er.Result()
	if err != nil {
		t.Fatal(err)
	}
	exp := ExpectedIntegrity{
		EncScheme:    res.Scheme,
		PlainSize:    int64Ptr(res.PlainSize),
		PlainSHA256:  res.PlainSHA256,
		CipherSize:   int64Ptr(res.CipherSize),
		CipherSHA256: res.CipherSHA256,
	}

	assertTampered := func(name string, data []byte, useKR *KeyRing, useBlobKey string, useExp ExpectedIntegrity) {
		t.Helper()
		dr, err := NewDecryptReader(bytes.NewReader(data), useKR, useBlobKey, useExp)
		if err == nil {
			_, err = io.ReadAll(dr)
		}
		if !errors.Is(err, ErrTampered) {
			t.Fatalf("%s: expected ErrTampered, got %v", name, err)
		}
	}

	assertTampered("empty", nil, kr, blobKey, exp)
	assertTampered("truncated header", cipherBytes[:30], kr, blobKey, exp)

	badMagic := append([]byte(nil), cipherBytes...)
	badMagic[0] = 'X'
	assertTampered("bad magic", badMagic, kr, blobKey, exp)

	badFlags := append([]byte(nil), cipherBytes...)
	badFlags[6] = 1
	assertTampered("bad header byte", badFlags, kr, blobKey, exp)

	badChunk1 := append([]byte(nil), cipherBytes...)
	badChunk1[EncHeaderSize+maxCipherChunkSize+10] ^= 0xff
	assertTampered("flipped payload byte chunk 1", badChunk1, kr, blobKey, exp)

	// Truncate exactly on chunk 0 boundary (missing chunk 1 + chunk 2).
	assertTampered("chunk boundary truncate", cipherBytes[:EncHeaderSize+maxCipherChunkSize], kr, blobKey, exp)

	// Swap chunk 0 and chunk 1.
	swappedChunks := append([]byte(nil), cipherBytes...)
	c0 := EncHeaderSize
	c1 := EncHeaderSize + maxCipherChunkSize
	for i := 0; i < maxCipherChunkSize; i++ {
		swappedChunks[c0+i], swappedChunks[c1+i] = swappedChunks[c1+i], swappedChunks[c0+i]
	}
	assertTampered("chunk reorder", swappedChunks, kr, blobKey, exp)

	// Append trailing bytes after exact final chunk.
	trailing := append(append([]byte(nil), cipherBytes...), 0, 1, 2, 3)
	assertTampered("trailing bytes", trailing, kr, blobKey, exp)

	// Append trailing bytes onto an exact 1-full-chunk ciphertext.
	fullOne := testData(EncChunkSize)
	erFull, _ := NewEncryptReader(bytes.NewReader(fullOne), kr, blobKey)
	cFull, _ := io.ReadAll(erFull)
	resFull, _ := erFull.Result()
	expFull := ExpectedIntegrity{
		EncScheme:    resFull.Scheme,
		PlainSize:    int64Ptr(resFull.PlainSize),
		PlainSHA256:  resFull.PlainSHA256,
		CipherSize:   int64Ptr(resFull.CipherSize),
		CipherSHA256: resFull.CipherSHA256,
	}
	assertTampered("trailing after full chunk", append(append([]byte(nil), cFull...), 0xaa), kr, blobKey, expFull)

	// File swapped across blobKey.
	assertTampered("wrong blobKey", cipherBytes, kr, "acct/switch/title/1/0/2", exp)

	// Wrong key.
	assertTampered("wrong key", cipherBytes, &KeyRing{Primary: wrongKey}, blobKey, exp)

	// Expected metadata mismatch (cipher digest or plain size).
	badExp := exp
	badExp.PlainSize = int64Ptr(res.PlainSize + 1)
	assertTampered("plain size mismatch", cipherBytes, kr, blobKey, badExp)

	badExp2 := exp
	badExp2.CipherSHA256 = sha256Hex([]byte("other"))
	assertTampered("cipher digest mismatch", cipherBytes, kr, blobKey, badExp2)

	// Legacy plaintext verification also rejects tampering.
	plainBytes := []byte("hello cloud saves")
	legExp := ExpectedIntegrity{PlainSize: int64Ptr(int64(len(plainBytes))), PlainSHA256: sha256Hex(plainBytes)}
	assertTampered("legacy plaintext bitflip", []byte("hello cloud save!"), nil, blobKey, legExp)
	assertTampered("legacy plaintext truncate", plainBytes[:5], nil, blobKey, legExp)
}

func TestParseEncryptionKey(t *testing.T) {
	hexKey := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	k, err := ParseEncryptionKey(hexKey)
	if err != nil || len(k) != 32 || k[0] != 0 || k[31] != 0x1f {
		t.Fatalf("ParseEncryptionKey(hex) = %x, %v", k, err)
	}
	if _, err := ParseEncryptionKey("   "); err == nil {
		t.Fatal("expected error for blank key")
	}
	k2, err := ParseEncryptionKey("arbitrary-passphrase")
	if err != nil || len(k2) != 32 {
		t.Fatalf("ParseEncryptionKey(passphrase) = %d bytes, %v", len(k2), err)
	}
	if def := DeriveDefaultBlobKey([]byte("cred-secret")); len(def) != 32 {
		t.Fatalf("DeriveDefaultBlobKey = %d bytes", len(def))
	}
}
