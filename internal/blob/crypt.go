package blob

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"strings"
)

const (
	// EncSchemeV1 identifies streaming 64 KiB chunked AES-256-GCM encryption bound to blobKey.
	EncSchemeV1 = "v1-aes256gcm-64k"

	// EncMagic is the 4-byte file header magic for encrypted save blobs.
	EncMagic = "OPSV"

	// encVersion is the binary format version stored in header byte 4.
	encVersion = byte(1)

	// EncHeaderSize is the fixed binary header size in bytes:
	// magic(4) + version(1) + reserved(3) + keyID(8) + chunkSize(4) + salt(32) + noncePrefix(8).
	EncHeaderSize = 60

	// EncChunkSize is the maximum plaintext size per authenticated chunk (64 KiB).
	EncChunkSize = 64 * 1024

	// EncTagSize is the AES-GCM authentication tag size per chunk.
	EncTagSize = 16

	maxCipherChunkSize = EncChunkSize + EncTagSize
)

// ErrTampered is returned when ciphertext authentication, header validation, size, or SHA-256 verification fails.
var ErrTampered = errors.New("blob: integrity or authentication check failed")

// KeyRing holds the active blob encryption key and optional fallback keys for decryption during key rotation.
type KeyRing struct {
	Primary   []byte
	Fallbacks [][]byte
}

// ParseEncryptionKey parses an explicit encryption key string (64-char hex, base64 encoding 32 bytes,
// 32-byte raw secret, or arbitrary non-empty passphrase derived via HKDF-SHA256).
func ParseEncryptionKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("blob: empty encryption key")
	}
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return normalizeAESKey([]byte(s)), nil
}

// DeriveDefaultBlobKey derives a domain-separated 32-byte blob encryption key from credentialKey.
func DeriveDefaultBlobKey(credentialKey []byte) []byte {
	if len(credentialKey) == 0 {
		return nil
	}
	key, err := hkdf.Key(sha256.New, credentialKey, []byte("openpak-saves-default-blob-key"), "openpak/saves/blob/v1", 32)
	if err != nil {
		sum := sha256.Sum256(append([]byte("openpak/saves/blob/v1:"), credentialKey...))
		return sum[:]
	}
	return key
}

func normalizeAESKey(key []byte) []byte {
	if len(key) == 32 {
		out := make([]byte, 32)
		copy(out, key)
		return out
	}
	sum := sha256.Sum256(key)
	return sum[:]
}

// KeyIDBytes returns the 8-byte key identifier for a master key.
func KeyIDBytes(key []byte) [8]byte {
	var id [8]byte
	if len(key) == 0 {
		return id
	}
	sum := sha256.Sum256(normalizeAESKey(key))
	copy(id[:], sum[:8])
	return id
}

// KeyID returns the lowercase 16-char hex identifier for a master key.
func KeyID(key []byte) string {
	if len(key) == 0 {
		return ""
	}
	id := KeyIDBytes(key)
	return hex.EncodeToString(id[:])
}

// CanEncrypt reports whether the key ring has a primary key configured.
func (kr *KeyRing) CanEncrypt() bool {
	return kr != nil && len(kr.Primary) > 0
}

func (kr *KeyRing) keysForID(id [8]byte) [][]byte {
	if kr == nil {
		return nil
	}
	var out [][]byte
	addIfMatch := func(k []byte) {
		if len(k) == 0 {
			return
		}
		kid := KeyIDBytes(k)
		if subtle.ConstantTimeCompare(kid[:], id[:]) == 1 {
			out = append(out, k)
		}
	}
	addIfMatch(kr.Primary)
	for _, k := range kr.Fallbacks {
		addIfMatch(k)
	}
	return out
}

// EncryptedSize returns the exact ciphertext byte size for plainSize under EncSchemeV1.
func EncryptedSize(plainSize int64) int64 {
	if plainSize < 0 {
		return -1
	}
	if plainSize == 0 {
		return int64(EncHeaderSize + EncTagSize)
	}
	chunks := (plainSize + EncChunkSize - 1) / EncChunkSize
	return int64(EncHeaderSize) + plainSize + chunks*EncTagSize
}

// EncResult holds plaintext and ciphertext sizes and SHA-256 digests produced by EncryptReader.
type EncResult struct {
	PlainSize    int64
	PlainSHA256  string
	CipherSize   int64
	CipherSHA256 string
	Scheme       string
	KeyID        string
}

// ExpectedIntegrity describes the recorded metadata verified by NewDecryptReader on read-back.
type ExpectedIntegrity struct {
	EncScheme    string
	PlainSize    *int64
	PlainSHA256  string
	CipherSize   *int64
	CipherSHA256 string
}

func deriveChunkAEAD(masterKey, salt []byte, blobKey string) (cipher.AEAD, error) {
	dek, err := hkdf.Key(sha256.New, normalizeAESKey(masterKey), salt, "openpak-saves-v1:"+blobKey, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func buildChunkNonce(noncePrefix []byte, chunkIdx uint32) [12]byte {
	var nonce [12]byte
	copy(nonce[:8], noncePrefix[:8])
	binary.BigEndian.PutUint32(nonce[8:12], chunkIdx)
	return nonce
}

func buildChunkAAD(hdr []byte, blobKey string, chunkIdx uint32, isFinal bool) []byte {
	aad := make([]byte, len(hdr)+len(blobKey)+5)
	copy(aad, hdr)
	copy(aad[len(hdr):], blobKey)
	binary.BigEndian.PutUint32(aad[len(hdr)+len(blobKey):], chunkIdx)
	if isFinal {
		aad[len(aad)-1] = 1
	}
	return aad
}

func readAtMost(r io.Reader, dst []byte) (n int, eof bool, err error) {
	for n < len(dst) {
		k, rerr := r.Read(dst[n:])
		if k > 0 {
			n += k
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return n, true, nil
			}
			return n, false, rerr
		}
	}
	return n, false, nil
}

// EncryptReader streams ciphertext under EncSchemeV1 while computing plaintext and ciphertext sizes and SHA-256 digests.
type EncryptReader struct {
	r            io.Reader
	blobKey      string
	keyID        string
	hdr          [EncHeaderSize]byte
	aead         cipher.AEAD
	plainHash    hash.Hash
	cipherHash   hash.Hash
	plainCount   int64
	cipherCount  int64
	plainBuf     [EncChunkSize + 1]byte
	carry        byte
	hasCarry     bool
	srcEOF       bool
	emittedFinal bool
	chunkIdx     uint32
	outBuf       []byte
	outOff       int
	err          error
	res          EncResult
}

// NewEncryptReader creates a streaming AEAD encrypting reader bound to blobKey.
func NewEncryptReader(r io.Reader, kr *KeyRing, blobKey string) (*EncryptReader, error) {
	if !kr.CanEncrypt() {
		return nil, errors.New("blob: encryption key ring has no primary key")
	}
	if blobKey == "" {
		return nil, errors.New("blob: empty blob key for encryption")
	}
	var salt [32]byte
	if _, err := io.ReadFull(rand.Reader, salt[:]); err != nil {
		return nil, err
	}
	var noncePrefix [8]byte
	if _, err := io.ReadFull(rand.Reader, noncePrefix[:]); err != nil {
		return nil, err
	}
	kidBytes := KeyIDBytes(kr.Primary)
	var hdr [EncHeaderSize]byte
	copy(hdr[0:4], EncMagic)
	hdr[4] = encVersion
	copy(hdr[8:16], kidBytes[:])
	binary.BigEndian.PutUint32(hdr[16:20], EncChunkSize)
	copy(hdr[20:52], salt[:])
	copy(hdr[52:60], noncePrefix[:])

	aead, err := deriveChunkAEAD(kr.Primary, salt[:], blobKey)
	if err != nil {
		return nil, err
	}

	cipherHash := sha256.New()
	cipherHash.Write(hdr[:])

	er := &EncryptReader{
		r:           r,
		blobKey:     blobKey,
		keyID:       KeyID(kr.Primary),
		hdr:         hdr,
		aead:        aead,
		plainHash:   sha256.New(),
		cipherHash:  cipherHash,
		cipherCount: EncHeaderSize,
		outBuf:      make([]byte, maxCipherChunkSize),
	}
	copy(er.outBuf[:EncHeaderSize], hdr[:])
	er.outBuf = er.outBuf[:EncHeaderSize]
	return er, nil
}

func (er *EncryptReader) Read(p []byte) (int, error) {
	if er.err != nil {
		return 0, er.err
	}
	for er.outOff >= len(er.outBuf) {
		if er.emittedFinal {
			return 0, io.EOF
		}
		if err := er.nextChunk(); err != nil {
			er.err = err
			return 0, err
		}
	}
	n := copy(p, er.outBuf[er.outOff:])
	er.outOff += n
	return n, nil
}

func (er *EncryptReader) nextChunk() error {
	var start int
	if er.hasCarry {
		er.plainBuf[0] = er.carry
		start = 1
		er.hasCarry = false
	}
	var n int
	if !er.srcEOF {
		readN, eof, err := readAtMost(er.r, er.plainBuf[start:])
		if err != nil {
			return err
		}
		n = start + readN
		er.srcEOF = eof
	} else {
		n = start
	}

	isFinal := n <= EncChunkSize
	chunkLen := n
	if !isFinal {
		chunkLen = EncChunkSize
		er.carry = er.plainBuf[EncChunkSize]
		er.hasCarry = true
	}

	if chunkLen > 0 {
		er.plainHash.Write(er.plainBuf[:chunkLen])
		er.plainCount += int64(chunkLen)
	}

	nonce := buildChunkNonce(er.hdr[52:60], er.chunkIdx)
	aad := buildChunkAAD(er.hdr[:], er.blobKey, er.chunkIdx, isFinal)
	sealed := er.aead.Seal(er.outBuf[:0], nonce[:], er.plainBuf[:chunkLen], aad)
	er.cipherHash.Write(sealed)
	er.cipherCount += int64(len(sealed))
	er.outBuf = sealed
	er.outOff = 0

	if isFinal {
		er.emittedFinal = true
		er.res = EncResult{
			PlainSize:    er.plainCount,
			PlainSHA256:  hex.EncodeToString(er.plainHash.Sum(nil)),
			CipherSize:   er.cipherCount,
			CipherSHA256: hex.EncodeToString(er.cipherHash.Sum(nil)),
			Scheme:       EncSchemeV1,
			KeyID:        er.keyID,
		}
	} else {
		if er.chunkIdx == math.MaxUint32 {
			return errors.New("blob: encrypted chunk index overflow")
		}
		er.chunkIdx++
	}
	return nil
}

// Result returns the integrity summary once EncryptReader has finished reading all plaintext.
func (er *EncryptReader) Result() (EncResult, error) {
	if er.err != nil {
		return EncResult{}, er.err
	}
	if !er.emittedFinal || er.outOff < len(er.outBuf) {
		return EncResult{}, errors.New("blob: encryption stream not yet finished")
	}
	return er.res, nil
}

// DecryptReader verifies and decrypts (or integrity-checks plaintext) a stream read from storage.
type DecryptReader struct {
	r            io.Reader
	kr           *KeyRing
	blobKey      string
	exp          ExpectedIntegrity
	started      bool
	done         bool
	err          error
	hdr          [EncHeaderSize]byte
	aead         cipher.AEAD
	plainHash    hash.Hash
	cipherHash   hash.Hash
	plainCount   int64
	cipherCount  int64
	encBuf       [maxCipherChunkSize + 1]byte
	plainBuf     []byte
	plainOff     int
	carry        byte
	hasCarry     bool
	srcEOF       bool
	emittedFinal bool
	chunkIdx     uint32
}

// NewDecryptReader returns a reader that verifies expected integrity and decrypts EncSchemeV1 streams,
// or verifies plaintext size/SHA-256 when exp.EncScheme is empty.
func NewDecryptReader(r io.Reader, kr *KeyRing, blobKey string, exp ExpectedIntegrity) (*DecryptReader, error) {
	if exp.EncScheme != "" && exp.EncScheme != EncSchemeV1 {
		return nil, fmt.Errorf("%w: unsupported encryption scheme %q", ErrTampered, exp.EncScheme)
	}
	if exp.EncScheme == EncSchemeV1 && kr == nil {
		return nil, fmt.Errorf("%w: missing key ring for encrypted blob", ErrTampered)
	}
	return &DecryptReader{
		r:          r,
		kr:         kr,
		blobKey:    blobKey,
		exp:        exp,
		plainHash:  sha256.New(),
		cipherHash: sha256.New(),
		plainBuf:   make([]byte, 0, EncChunkSize),
	}, nil
}

func (dr *DecryptReader) Read(p []byte) (int, error) {
	if dr.err != nil {
		return 0, dr.err
	}
	if dr.exp.EncScheme == "" {
		return dr.readPlaintext(p)
	}
	if !dr.started {
		dr.started = true
		if err := dr.readHeader(); err != nil {
			dr.err = err
			return 0, err
		}
	}
	for dr.plainOff >= len(dr.plainBuf) {
		if dr.done {
			return 0, io.EOF
		}
		if err := dr.nextChunk(); err != nil {
			dr.err = err
			return 0, err
		}
	}
	n := copy(p, dr.plainBuf[dr.plainOff:])
	dr.plainOff += n
	if dr.emittedFinal && dr.plainOff >= len(dr.plainBuf) {
		dr.done = true
	}
	return n, nil
}

func (dr *DecryptReader) readPlaintext(p []byte) (int, error) {
	if dr.done {
		return 0, io.EOF
	}
	n, rerr := dr.r.Read(p)
	if n > 0 {
		dr.plainHash.Write(p[:n])
		dr.plainCount += int64(n)
	}
	if rerr != nil {
		if errors.Is(rerr, io.EOF) {
			if err := dr.verifyPlainEOF(); err != nil {
				dr.err = err
				return n, err
			}
			dr.done = true
			return n, io.EOF
		}
		dr.err = rerr
		return n, rerr
	}
	return n, nil
}

func (dr *DecryptReader) readHeader() error {
	if _, err := io.ReadFull(dr.r, dr.hdr[:]); err != nil {
		return fmt.Errorf("%w: truncated or unreadable header (%v)", ErrTampered, err)
	}
	dr.cipherHash.Write(dr.hdr[:])
	dr.cipherCount = EncHeaderSize

	if string(dr.hdr[0:4]) != EncMagic || dr.hdr[4] != encVersion {
		return fmt.Errorf("%w: invalid header magic/version", ErrTampered)
	}
	if dr.hdr[5] != 0 || dr.hdr[6] != 0 || dr.hdr[7] != 0 {
		return fmt.Errorf("%w: invalid header flags", ErrTampered)
	}
	if binary.BigEndian.Uint32(dr.hdr[16:20]) != EncChunkSize {
		return fmt.Errorf("%w: invalid chunk size", ErrTampered)
	}
	var kid [8]byte
	copy(kid[:], dr.hdr[8:16])
	keys := dr.kr.keysForID(kid)
	if len(keys) == 0 {
		return fmt.Errorf("%w: unknown key id %x", ErrTampered, kid)
	}
	// If multiple keys share an 8-byte key ID prefix (negligible probability), validate chunk 0 tag or derive from first;
	// store the first matching AEAD (Wait: handle rare 64-bit collision? Not realistic, and key IDs are unique per configured key).
	aead, err := deriveChunkAEAD(keys[0], dr.hdr[20:52], dr.blobKey)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTampered, err)
	}
	dr.aead = aead
	return nil
}

func (dr *DecryptReader) nextChunk() error {
	var start int
	if dr.hasCarry {
		dr.encBuf[0] = dr.carry
		start = 1
		dr.hasCarry = false
	}
	var n int
	if !dr.srcEOF {
		readN, eof, err := readAtMost(dr.r, dr.encBuf[start:])
		if err != nil {
			return err
		}
		n = start + readN
		dr.srcEOF = eof
	} else {
		n = start
	}
	if n < EncTagSize {
		return fmt.Errorf("%w: truncated chunk (%d bytes)", ErrTampered, n)
	}

	isFinal := n <= maxCipherChunkSize
	ctLen := n
	if !isFinal {
		ctLen = maxCipherChunkSize
		dr.carry = dr.encBuf[maxCipherChunkSize]
		dr.hasCarry = true
	}

	ct := dr.encBuf[:ctLen]
	dr.cipherHash.Write(ct)
	dr.cipherCount += int64(ctLen)

	nonce := buildChunkNonce(dr.hdr[52:60], dr.chunkIdx)
	aad := buildChunkAAD(dr.hdr[:], dr.blobKey, dr.chunkIdx, isFinal)
	pt, err := dr.aead.Open(dr.plainBuf[:0], nonce[:], ct, aad)
	if err != nil {
		return fmt.Errorf("%w: chunk %d auth failed", ErrTampered, dr.chunkIdx)
	}
	if len(pt) > 0 {
		dr.plainHash.Write(pt)
		dr.plainCount += int64(len(pt))
	}
	dr.plainBuf = pt
	dr.plainOff = 0

	if isFinal {
		if err := dr.verifyEOF(); err != nil {
			return err
		}
		dr.emittedFinal = true
		if len(pt) == 0 {
			dr.done = true
		}
	} else {
		if dr.chunkIdx == math.MaxUint32 {
			return fmt.Errorf("%w: chunk index overflow", ErrTampered)
		}
		dr.chunkIdx++
	}
	return nil
}

func (dr *DecryptReader) verifyPlainEOF() error {
	if dr.exp.PlainSize != nil && dr.plainCount != *dr.exp.PlainSize {
		return fmt.Errorf("%w: size mismatch (got %d, want %d)", ErrTampered, dr.plainCount, *dr.exp.PlainSize)
	}
	if dr.exp.PlainSHA256 != "" {
		got := hex.EncodeToString(dr.plainHash.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(got), []byte(strings.ToLower(dr.exp.PlainSHA256))) != 1 {
			return fmt.Errorf("%w: plaintext digest mismatch", ErrTampered)
		}
	}
	if dr.exp.CipherSize != nil && dr.plainCount != *dr.exp.CipherSize {
		return fmt.Errorf("%w: plaintext cipher size mismatch", ErrTampered)
	}
	return nil
}

func (dr *DecryptReader) verifyEOF() error {
	if err := dr.verifyPlainSizeAndHash(); err != nil {
		return err
	}
	if dr.exp.CipherSize != nil && dr.cipherCount != *dr.exp.CipherSize {
		return fmt.Errorf("%w: ciphertext size mismatch (got %d, want %d)", ErrTampered, dr.cipherCount, *dr.exp.CipherSize)
	}
	if dr.exp.CipherSHA256 != "" {
		got := hex.EncodeToString(dr.cipherHash.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(got), []byte(strings.ToLower(dr.exp.CipherSHA256))) != 1 {
			return fmt.Errorf("%w: ciphertext digest mismatch", ErrTampered)
		}
	}
	return nil
}

func (dr *DecryptReader) verifyPlainSizeAndHash() error {
	if dr.exp.PlainSize != nil && dr.plainCount != *dr.exp.PlainSize {
		return fmt.Errorf("%w: plaintext size mismatch (got %d, want %d)", ErrTampered, dr.plainCount, *dr.exp.PlainSize)
	}
	if dr.exp.PlainSHA256 != "" {
		got := hex.EncodeToString(dr.plainHash.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(got), []byte(strings.ToLower(dr.exp.PlainSHA256))) != 1 {
			return fmt.Errorf("%w: plaintext digest mismatch", ErrTampered)
		}
	}
	return nil
}
