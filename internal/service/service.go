// Package service is the rules over the index and the bytes together: which backend an
// account writes to, whether the allowance permits it, and what happens to a version's bytes
// when the index retires it. Both HTTP surfaces (the internal API and the Switch handlers)
// are thin over this.
package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"openpak/saves/internal/blob"
	"openpak/saves/internal/store"
)

const maxPreVerifyBytes = 16 << 20

type cachedBackend struct {
	cfgHash [32]byte
	b       blob.Backend
}

type Service struct {
	Store         *store.Store
	Local         blob.Backend
	Allowance     int64        // bytes of Local per account
	CredentialKey []byte       // seals storage settings
	BlobKeys      blob.KeyRing // AEAD keys for remote save blobs; empty Primary derives from CredentialKey
	Providers     blob.Providers
	URLKey        []byte // signs blob URLs the allowance backend hands out
	// UploadHost and DownloadHost are the console-facing names the signed blob URLs carry;
	// the adapter forwards both here.
	UploadHost, DownloadHost string
	// BlobRetention is how many versions of a neutral blob each platform keeps ("default" for the rest).
	BlobRetention map[string]int
	BlobMax       int64 // largest neutral blob (icon + data) accepted, 0 = no limit

	backendsMu   sync.Mutex
	backends     map[string]cachedBackend
	prevBackends map[string]cachedBackend

	movesMu sync.Mutex
	moving  map[string]bool
}

// ShouldEncrypt reports whether blobs stored on backendKind receive server-side AEAD encryption.
func ShouldEncrypt(backendKind string) bool {
	return backendKind != "" && backendKind != blob.Local
}

func (s *Service) blobKeyRing() *blob.KeyRing {
	if len(s.BlobKeys.Primary) > 0 {
		return &s.BlobKeys
	}
	if def := blob.DeriveDefaultBlobKey(s.CredentialKey); len(def) > 0 {
		return &blob.KeyRing{Primary: def, Fallbacks: s.BlobKeys.Fallbacks}
	}
	return &s.BlobKeys
}

// InvalidateBackend evicts any cached remote storage clients for account.
func (s *Service) InvalidateBackend(account string) {
	s.backendsMu.Lock()
	if s.backends != nil {
		delete(s.backends, account)
	}
	if s.prevBackends != nil {
		delete(s.prevBackends, account)
	}
	s.backendsMu.Unlock()
}

// InvalidatePrevBackend evicts only the temporary previous-drive client for account.
func (s *Service) InvalidatePrevBackend(account string) {
	s.backendsMu.Lock()
	if s.prevBackends != nil {
		delete(s.prevBackends, account)
	}
	s.backendsMu.Unlock()
}

// BackendFor is where an account writes new versions: its own storage when it has connected
// some, else the allowance. The location it returns is what the version row records.
func (s *Service) BackendFor(ctx context.Context, account string) (store.Location, blob.Backend, error) {
	local := store.Location{Backend: blob.Local, ID: blob.Local}
	st, err := s.Store.Settings(ctx, account)
	if errors.Is(err, store.ErrNotFound) {
		return local, s.Local, nil
	}
	if err != nil {
		return store.Location{}, nil, err
	}
	cfg, err := blob.OpenConfig(s.CredentialKey, st.Config)
	if err != nil {
		return store.Location{}, nil, err
	}
	b, err := s.open(account, st, cfg)
	if err != nil {
		return store.Location{}, nil, err
	}
	return store.Location{Backend: st.Kind, ID: cfg.LocationID()}, b, nil
}

// BackendAt opens the storage a stored version was written to. If the account has since
// pointed at a different bucket, share or drive, this refuses: the bytes are in the old place,
// and both reading and deleting the new one would be wrong. Versions written before locations
// were recorded carry no id and are taken at their word.
func (s *Service) BackendAt(ctx context.Context, account string, loc store.Location) (blob.Backend, error) {
	if loc.Backend == blob.Local {
		return s.Local, nil
	}
	st, err := s.Store.Settings(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("this version lives in storage that is no longer connected")
	}
	cfg, err := blob.OpenConfig(s.CredentialKey, st.Config)
	if err != nil {
		return nil, err
	}
	if loc.ID == "" && cfg.Kind == loc.Backend || loc.ID != "" && cfg.LocationID() == loc.ID {
		return s.open(account, st, cfg)
	}
	// During a drive-to-drive switch, the old drive stays reachable until every version has
	// transferred off it and its credentials are cleared.
	if len(st.PrevConfig) > 0 {
		if prevCfg, perr := blob.OpenConfig(s.CredentialKey, st.PrevConfig); perr == nil {
			if (loc.ID == "" && prevCfg.Kind == loc.Backend) || (loc.ID != "" && prevCfg.LocationID() == loc.ID) {
				return s.openPrev(account, st, prevCfg)
			}
		}
	}
	if loc.ID == "" {
		return s.open(account, st, cfg)
	}
	return nil, fmt.Errorf("this version lives in %s, and the connected storage is %s: reconnect that storage to reach it", loc.ID, cfg.LocationID())
}

// open builds or returns a cached backend from settings and keeps its credential current: a
// provider that replaces the refresh token gets the replacement sealed back into the same
// settings row, and only while that row is still the one this backend was opened from.
func (s *Service) open(account string, st *store.Settings, cfg blob.Config) (blob.Backend, error) {
	cfgSum := sha256.Sum256(st.Config)
	s.backendsMu.Lock()
	if cached, ok := s.backends[account]; ok && cached.cfgHash == cfgSum {
		s.backendsMu.Unlock()
		return cached.b, nil
	}
	s.backendsMu.Unlock()

	b, err := blob.NewBackend(cfg, s.Providers)
	if err != nil {
		return nil, err
	}
	if r, ok := b.(blob.Rotator); ok {
		seen := st.Config
		r.OnRotate(func(oc blob.OAuthConfig) {
			cfg.OAuth = &oc
			sealed, err := blob.SealConfig(s.CredentialKey, cfg)
			if err != nil {
				log.Printf("[saves] %s: sealing the rotated credential: %v", account, err)
				return
			}
			if err := s.Store.UpdateConfig(context.Background(), account, seen, sealed); err != nil {
				log.Printf("[saves] %s: the rotated credential was not stored (storage changed underneath?): %v", account, err)
				return
			}
			prevSum := sha256.Sum256(seen)
			newSum := sha256.Sum256(sealed)
			seen = sealed
			s.backendsMu.Lock()
			if c, ok := s.backends[account]; ok && c.cfgHash == prevSum {
				c.cfgHash = newSum
				s.backends[account] = c
			}
			s.backendsMu.Unlock()
		})
	}
	s.backendsMu.Lock()
	if s.backends == nil {
		s.backends = map[string]cachedBackend{}
	}
	// If two concurrent callers missed cache together, return the winner so cached folder/token state stays shared.
	if cached, ok := s.backends[account]; ok && cached.cfgHash == cfgSum {
		s.backendsMu.Unlock()
		return cached.b, nil
	}
	s.backends[account] = cachedBackend{cfgHash: cfgSum, b: b}
	s.backendsMu.Unlock()
	return b, nil
}

func (s *Service) openPrev(account string, st *store.Settings, cfg blob.Config) (blob.Backend, error) {
	cfgSum := sha256.Sum256(st.PrevConfig)
	s.backendsMu.Lock()
	if cached, ok := s.prevBackends[account]; ok && cached.cfgHash == cfgSum {
		s.backendsMu.Unlock()
		return cached.b, nil
	}
	s.backendsMu.Unlock()

	b, err := blob.NewBackend(cfg, s.Providers)
	if err != nil {
		return nil, err
	}
	if r, ok := b.(blob.Rotator); ok {
		seen := st.PrevConfig
		r.OnRotate(func(oc blob.OAuthConfig) {
			cfg.OAuth = &oc
			sealed, err := blob.SealConfig(s.CredentialKey, cfg)
			if err != nil {
				return
			}
			if err := s.Store.UpdatePrevConfig(context.Background(), account, seen, sealed); err != nil {
				return
			}
			prevSum := sha256.Sum256(seen)
			newSum := sha256.Sum256(sealed)
			seen = sealed
			s.backendsMu.Lock()
			if c, ok := s.prevBackends[account]; ok && c.cfgHash == prevSum {
				c.cfgHash = newSum
				s.prevBackends[account] = c
			}
			s.backendsMu.Unlock()
		})
	}
	s.backendsMu.Lock()
	if s.prevBackends == nil {
		s.prevBackends = map[string]cachedBackend{}
	}
	if cached, ok := s.prevBackends[account]; ok && cached.cfgHash == cfgSum {
		s.backendsMu.Unlock()
		return cached.b, nil
	}
	s.prevBackends[account] = cachedBackend{cfgHash: cfgSum, b: b}
	s.backendsMu.Unlock()
	return b, nil
}

// CheckAllowance refuses a write of wanted bytes to the allowance backend when it would not
// fit. Other backends are the player's own and have no limit here.
func (s *Service) CheckAllowance(ctx context.Context, account, backend string, wanted int64) error {
	if backend != blob.Local {
		return nil
	}
	used, _, err := s.Store.Usage(ctx, account, blob.Local)
	if err != nil {
		return err
	}
	if used+wanted > s.Allowance {
		return store.ErrQuota{Used: used, Limit: s.Allowance, Wanted: wanted}
	}
	return nil
}

// Key is where a part's bytes go: stable, unique, and readable in a bucket listing.
func Key(account, platform, title string, versionID int64, idx int) string {
	return fmt.Sprintf("%s/%s/%s/%d/%d", account, platform, title, versionID, idx)
}

// DeleteBlobs removes every part of a version from its backend and forgets the row. Failures
// are logged and the row stays deleted-but-present so a later sweep can retry.
func (s *Service) DeleteBlobs(ctx context.Context, account string, v store.Version) {
	b, err := s.BackendAt(ctx, account, v.Loc())
	if err != nil {
		log.Printf("[saves] version %d: backend unavailable, blobs kept: %v", v.ID, err)
		return
	}
	for _, p := range v.Parts {
		// A version restored from this one shares its parts' keys: those bytes are still
		// somebody's current save.
		used, err := s.Store.KeyInUse(ctx, p.Key, v.ID, v.Loc())
		if err != nil {
			log.Printf("[saves] version %d part %d: %v", v.ID, p.ID, err)
			return
		}
		if used {
			continue
		}
		if err := b.Delete(ctx, p.Key); err != nil {
			log.Printf("[saves] version %d part %d: delete: %v", v.ID, p.ID, err)
			return
		}
	}
	_ = s.Store.Forget(ctx, v.ID)
}

func (s *Service) claimMove(account string) bool {
	s.movesMu.Lock()
	defer s.movesMu.Unlock()
	if s.moving == nil {
		s.moving = map[string]bool{}
	}
	if s.moving[account] {
		return false
	}
	s.moving[account] = true
	return true
}

func (s *Service) releaseMove(account string) {
	s.movesMu.Lock()
	delete(s.moving, account)
	s.movesMu.Unlock()
}

func (s *Service) IsMoving(account string) bool {
	s.movesMu.Lock()
	defer s.movesMu.Unlock()
	return s.moving[account]
}

// StartMove launches Move in the background unless one is already running for account.
// It records move_state="moving" synchronously before returning so callers see it immediately.
func (s *Service) StartMove(account string, toAllowance, localOnly bool) bool {
	if !s.claimMove(account) {
		return false
	}
	_ = s.Store.SetMoveState(context.Background(), account, "moving")
	go func() {
		defer s.releaseMove(account)
		s.runMove(account, toAllowance, localOnly)
	}()
	return true
}

// StartMoveLocal moves an account's OpenPak-hosted saves onto its newly connected storage in
// the background, freeing the bytes from OpenPak's own storage once each copy is verified.
func (s *Service) StartMoveLocal(account string) bool {
	return s.StartMove(account, false, true)
}

// StartTransferToConnected moves every save not yet at the active connected drive (both
// OpenPak-hosted saves and saves from a previous drive being switched away from) onto the
// connected drive, deleting each source copy once verified and disconnecting the old drive
// when done.
func (s *Service) StartTransferToConnected(account string) bool {
	return s.StartMove(account, false, false)
}

// Move copies every live version that is not already at the destination into it, verifies each
// object by reading it back, and only then points the index at the copy. The source bytes go
// right after each version switches over, and only the ones nothing else still refers to.
//
// It is durable in the only way that matters: nothing is deleted before the index points at a
// verified copy, so a crash leaves at worst an orphan at the destination and a version still
// readable where it was. Running it again picks up whatever is still in the old place — which
// is what "resume" means here, rather than a job queue.
//
// toAllowance moves the other way, back onto OpenPak's own storage, and is bounded by it.
func (s *Service) Move(account string, toAllowance bool) {
	if !s.claimMove(account) {
		return
	}
	defer s.releaseMove(account)
	s.runMove(account, toAllowance, false)
}

func (s *Service) runMove(account string, toAllowance, localOnly bool) {
	ctx := context.Background()
	fail := func(err error) {
		log.Printf("[saves] move %s: %v", account, err)
		_ = s.Store.SetMoveState(ctx, account, "failed: "+err.Error())
	}
	dstLoc, dst := store.Location{Backend: blob.Local, ID: blob.Local}, s.Local
	if !toAllowance {
		var err error
		if dstLoc, dst, err = s.BackendFor(ctx, account); err != nil {
			fail(err)
			return
		}
		if dstLoc.Backend == blob.Local {
			fail(errors.New("no storage connected"))
			return
		}
	}
	_ = s.Store.SetMoveState(ctx, account, "moving")
	var (
		vs  []store.Version
		err error
	)
	if !toAllowance && localOnly {
		vs, err = s.Store.LiveVersions(ctx, account, blob.Local)
	} else {
		vs, err = s.Store.LiveVersionsElsewhere(ctx, account, dstLoc)
	}
	if err != nil {
		fail(err)
		return
	}
	copied := map[string]store.Part{}
	for i, v := range vs {
		src, err := s.BackendAt(ctx, account, v.Loc())
		if err != nil {
			fail(fmt.Errorf("version %d: %w", v.ID, err))
			return
		}
		if toAllowance {
			if err := s.CheckAllowance(ctx, account, blob.Local, v.Size); err != nil {
				fail(fmt.Errorf("version %d: %w", v.ID, err))
				return
			}
		}
		var movedParts []store.Part
		for _, p := range v.Parts {
			if prev, ok := copied[p.Key]; ok {
				movedParts = append(movedParts, applyMovedMetadata(p, prev))
				continue
			}
			if existing, eerr := s.Store.PartAtLocation(ctx, p.Key, dstLoc); eerr == nil {
				if verified, ok := s.verifyExistingAtDest(ctx, account, &v, dst, p, *existing); ok {
					copied[p.Key] = verified
					movedParts = append(movedParts, verified)
					continue
				}
			}
			mp, err := s.movePartVerified(ctx, account, &v, src, dst, dstLoc.Backend, p)
			if err != nil {
				fail(fmt.Errorf("version %d: %w", v.ID, err))
				return
			}
			copied[p.Key] = mp
			movedParts = append(movedParts, mp)
		}
		if err := s.Store.SetLocationAndParts(ctx, v.ID, dstLoc, movedParts); err != nil {
			fail(err)
			return
		}
		// Delete source bytes right after the version is verified and switched over, so any
		// interruption still leaves already-migrated saves freed from OpenPak's own storage.
		srcLoc := v.Loc()
		for _, p := range v.Parts {
			used, err := s.Store.KeyInUse(ctx, p.Key, v.ID, srcLoc)
			if err != nil || used {
				continue
			}
			if err := src.Delete(ctx, p.Key); err != nil {
				log.Printf("[saves] move %s: the old storage kept %s: %v", account, p.Key, err)
			}
		}
		_ = s.Store.SetMoveState(ctx, account, fmt.Sprintf("moving: %d of %d", i+1, len(vs)))
	}
	// If this transfer was part of a drive-to-drive switch, disconnect the old drive as soon as
	// no live versions remain on it.
	if !toAllowance {
		if st, serr := s.Store.Settings(ctx, account); serr == nil && len(st.PrevConfig) > 0 {
			if prevCfg, perr := blob.OpenConfig(s.CredentialKey, st.PrevConfig); perr == nil {
				prevLoc := store.Location{Backend: prevCfg.Kind, ID: prevCfg.LocationID()}
				if left, cerr := s.Store.CountLiveAtLocation(ctx, account, prevLoc); cerr == nil && left == 0 {
					if err := s.Store.ClearPrevSettings(ctx, account); err != nil {
						log.Printf("[saves] move %s: clearing previous drive: %v", account, err)
					} else {
						s.InvalidatePrevBackend(account)
						s.Store.Audit(ctx, account, "storage_switch_complete", map[string]any{"from": prevLoc.ID, "to": dstLoc.ID, "versions": len(vs)})
					}
				}
			}
		}
	}
	s.Store.Audit(ctx, account, "move", map[string]any{"versions": len(vs), "to": dstLoc.ID})
	_ = s.Store.SetMoveState(ctx, account, fmt.Sprintf("done: %d versions", len(vs)))
}

func applyMovedMetadata(dstPart, metaSrc store.Part) store.Part {
	out := dstPart
	out.ContentSHA256 = metaSrc.ContentSHA256
	out.EncScheme = metaSrc.EncScheme
	out.EncKeyID = metaSrc.EncKeyID
	out.CipherSize = metaSrc.CipherSize
	out.CipherSHA256 = metaSrc.CipherSHA256
	return out
}

func (s *Service) verifyExistingAtDest(ctx context.Context, account string, v *store.Version, dst blob.Backend, srcPart, existing store.Part) (store.Part, bool) {
	if srcPart.Size != nil && (existing.Size == nil || *existing.Size != *srcPart.Size) {
		return store.Part{}, false
	}
	if srcPart.ContentSHA256 != "" && existing.ContentSHA256 != srcPart.ContentSHA256 {
		return store.Part{}, false
	}
	back, _, err := s.openPartWithBackend(ctx, dst, account, v, existing)
	if err != nil {
		return store.Part{}, false
	}
	_, copyErr := io.Copy(io.Discard, back)
	_ = back.Close()
	if copyErr != nil {
		return store.Part{}, false
	}
	return applyMovedMetadata(srcPart, existing), true
}

// movePartVerified verifies and decrypts one part from src, streams it to dst (encrypting
// when dst is remote), reads the destination copy back to verify every byte and AEAD tag,
// and returns the part metadata to record after the copy is proven.
func (s *Service) movePartVerified(ctx context.Context, account string, v *store.Version, src, dst blob.Backend, dstKind string, p store.Part) (store.Part, error) {
	rc, plainSize, err := s.openPartWithBackend(ctx, src, account, v, p)
	if err != nil {
		return store.Part{}, fmt.Errorf("read %s: %w", p.Key, err)
	}
	pw, putErr := s.PutPart(ctx, dst, dstKind, &p, rc, plainSize)
	_ = rc.Close()
	if putErr != nil {
		return store.Part{}, fmt.Errorf("write %s: %w", p.Key, putErr)
	}
	verifyPart := p
	ps := pw.PlainSize
	verifyPart.Size = &ps
	verifyPart.ContentSHA256 = pw.ContentSHA256
	verifyPart.EncScheme = pw.EncScheme
	verifyPart.EncKeyID = pw.EncKeyID
	verifyPart.CipherSize = pw.CipherSize
	verifyPart.CipherSHA256 = pw.CipherSHA256

	back, _, err := s.openPartWithBackend(ctx, dst, account, v, verifyPart)
	if err != nil {
		_ = dst.Delete(ctx, p.Key)
		return store.Part{}, fmt.Errorf("read back %s: %w", p.Key, err)
	}
	_, copyErr := io.Copy(io.Discard, back)
	_ = back.Close()
	if copyErr != nil {
		_ = dst.Delete(ctx, p.Key)
		return store.Part{}, fmt.Errorf("read back %s: %w", p.Key, copyErr)
	}
	return verifyPart, nil
}

// Quota is the limit NewVersion reserves against: the allowance on the hosted backend, and
// nothing on the player's own storage.
func (s *Service) Quota(backend string) int64 {
	if backend == blob.Local {
		return s.Allowance
	}
	return 0
}

// Sweep abandons uploads that timed out, then retries the deletions that failed: a backend
// that was unreachable when a version was retired leaves a tombstone, and nothing else ever
// comes back for it.
func (s *Service) Sweep(ctx context.Context) {
	vs, err := s.Store.Expired(ctx)
	if err != nil {
		log.Printf("[saves] sweep: %v", err)
		return
	}
	for _, v := range vs {
		if _, err := s.Store.MarkDeleted(ctx, v.ID); err == nil {
			// The account is not on the version; parts carry keys whose first segment is it.
			acct := strings.SplitN(firstKey(v), "/", 2)[0]
			s.DeleteBlobs(ctx, acct, v)
		}
	}
	dead, err := s.Store.Tombstones(ctx, 200)
	if err != nil {
		log.Printf("[saves] sweep tombstones: %v", err)
		return
	}
	for _, v := range dead {
		s.DeleteBlobs(ctx, strings.SplitN(firstKey(v), "/", 2)[0], v)
	}
	// Retention for saves that nobody uploads to again (Finish prunes only the save it completes).
	over, err := s.Store.PruneOverflow(ctx, 50)
	if err != nil {
		log.Printf("[saves] sweep retention: %v", err)
	}
	for _, v := range over {
		s.DeleteBlobs(ctx, strings.SplitN(firstKey(v), "/", 2)[0], v)
	}
	if len(over) > 0 {
		log.Printf("[saves] sweep retention: pruned %d old version(s) beyond the newest %d", len(over), store.Keep)
	}
}

func firstKey(v store.Version) string {
	if len(v.Parts) > 0 {
		return v.Parts[0].Key
	}
	return ""
}

// ---- signed blob URLs for the allowance backend ----
//
// The console PUTs and GETs bytes on the upload and download hosts with no bearer, exactly as
// it does against Nintendo's S3. The URL itself is the credential: a part id, an expiry and
// an HMAC over both and the method.

func (s *Service) sign(method string, partID int64, exp int64) string {
	m := hmac.New(sha256.New, s.URLKey)
	fmt.Fprintf(m, "%s|%d|%d", method, partID, exp)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Service) BlobURL(method string, partID int64, ttl time.Duration) string {
	exp := time.Now().Add(ttl).Unix()
	host := s.DownloadHost
	if method == "PUT" {
		host = s.UploadHost
	}
	return fmt.Sprintf("https://%s/blob/%d?exp=%d&sig=%s", host, partID, exp, s.sign(method, partID, exp))
}

// VerifyBlobURL checks a request against the signature its URL carries and returns the part id.
func (s *Service) VerifyBlobURL(method, path, expStr, sig string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimPrefix(path, "/blob/"), 10, 64)
	if err != nil {
		return 0, false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return 0, false
	}
	if !hmac.Equal([]byte(sig), []byte(s.sign(method, id, exp))) {
		return 0, false
	}
	return id, true
}

// PutPart streams a body into a part on b (encrypting remote backends under EncSchemeV1)
// and returns the recorded sizes and SHA-256 integrity metadata.
func (s *Service) PutPart(ctx context.Context, b blob.Backend, backendKind string, p *store.Part, body io.Reader, size int64) (store.PartWrite, error) {
	if ShouldEncrypt(backendKind) {
		er, err := blob.NewEncryptReader(body, s.blobKeyRing(), p.Key)
		if err != nil {
			return store.PartWrite{}, err
		}
		encSize := blob.EncryptedSize(size)
		if err := b.Put(ctx, p.Key, er, encSize); err != nil {
			return store.PartWrite{}, err
		}
		res, err := er.Result()
		if err != nil {
			return store.PartWrite{}, err
		}
		csz := res.CipherSize
		return store.PartWrite{
			PlainSize:     res.PlainSize,
			Digest:        res.PlainSHA256,
			ContentSHA256: res.PlainSHA256,
			EncScheme:     res.Scheme,
			EncKeyID:      res.KeyID,
			CipherSize:    &csz,
			CipherSHA256:  res.CipherSHA256,
		}, nil
	}
	h := sha256.New()
	cr := &countingReader{r: io.TeeReader(body, h)}
	if err := b.Put(ctx, p.Key, cr, size); err != nil {
		return store.PartWrite{}, err
	}
	digest := fmt.Sprintf("%x", h.Sum(nil))
	return store.PartWrite{
		PlainSize:     cr.n,
		Digest:        digest,
		ContentSHA256: digest,
	}, nil
}

// OpenPart opens a part for account/version, decrypting it if encrypted and verifying AEAD tags,
// ciphertext size/SHA-256, and plaintext size/SHA-256.
func (s *Service) OpenPart(ctx context.Context, account string, v *store.Version, p store.Part) (io.ReadCloser, int64, error) {
	b, err := s.BackendAt(ctx, account, v.Loc())
	if err != nil {
		return nil, 0, err
	}
	return s.openPartWithBackend(ctx, b, account, v, p)
}

func (s *Service) openPartWithBackend(ctx context.Context, b blob.Backend, account string, v *store.Version, p store.Part) (io.ReadCloser, int64, error) {
	raw, rawSize, err := b.Get(ctx, p.Key)
	if err != nil {
		return nil, 0, err
	}
	reportTamper := func(terr error) {
		if !errors.Is(terr, blob.ErrTampered) {
			return
		}
		log.Printf("[saves] TAMPER DETECTED account=%s version=%d part=%d key=%s: %v", account, v.ID, p.ID, p.Key, terr)
		s.Store.Audit(context.WithoutCancel(ctx), account, "tamper_detected", map[string]any{
			"version_id": v.ID,
			"part_id":    p.ID,
			"key":        p.Key,
			"reason":     terr.Error(),
		})
	}
	if p.CipherSize != nil && rawSize >= 0 && rawSize != *p.CipherSize {
		_ = raw.Close()
		terr := fmt.Errorf("%w: ciphertext size %d != %d", blob.ErrTampered, rawSize, *p.CipherSize)
		reportTamper(terr)
		return nil, 0, terr
	}

	plainSHA := p.ContentSHA256
	if plainSHA == "" && strings.HasPrefix(p.Digest, "sha256:") {
		plainSHA = strings.TrimPrefix(p.Digest, "sha256:")
	}
	exp := blob.ExpectedIntegrity{
		EncScheme:    p.EncScheme,
		PlainSize:    p.Size,
		PlainSHA256:  plainSHA,
		CipherSize:   p.CipherSize,
		CipherSHA256: p.CipherSHA256,
	}
	dr, err := blob.NewDecryptReader(raw, s.blobKeyRing(), p.Key, exp)
	if err != nil {
		_ = raw.Close()
		reportTamper(err)
		return nil, 0, err
	}

	outSize := int64(-1)
	if p.Size != nil {
		outSize = *p.Size
	} else if p.EncScheme == "" {
		outSize = rawSize
	}
	if outSize >= 0 && outSize <= maxPreVerifyBytes {
		data, rerr := io.ReadAll(io.LimitReader(dr, maxPreVerifyBytes+1))
		_ = raw.Close()
		if rerr != nil {
			reportTamper(rerr)
			return nil, 0, rerr
		}
		if int64(len(data)) > maxPreVerifyBytes {
			terr := fmt.Errorf("%w: decoded part exceeded expected bound", blob.ErrTampered)
			reportTamper(terr)
			return nil, 0, terr
		}
		return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
	}
	return &verifiedReadCloser{rc: raw, dr: dr, report: reportTamper}, outSize, nil
}

type verifiedReadCloser struct {
	rc       io.ReadCloser
	dr       io.Reader
	report   func(error)
	reported bool
}

func (v *verifiedReadCloser) Read(p []byte) (int, error) {
	n, err := v.dr.Read(p)
	if err != nil && !v.reported && errors.Is(err, blob.ErrTampered) {
		v.reported = true
		v.report(err)
	}
	return n, err
}

func (v *verifiedReadCloser) Close() error {
	return v.rc.Close()
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// PurgeRetired deletes every retired (emulator-era) version: the bytes from whichever backend
// holds them, then the rows. It reports how many versions and bytes that was and how many
// tombstones are left (a backend that was unavailable keeps its blobs, and the sweep retries).
func (s *Service) PurgeRetired(ctx context.Context) (versions, bytes int64, left int, err error) {
	if versions, bytes, err = s.Store.Retired(ctx); err != nil {
		return
	}
	if _, err = s.Store.DeleteRetired(ctx); err != nil {
		return
	}
	for {
		dead, terr := s.Store.Tombstones(ctx, 200)
		if terr != nil {
			err = terr
			return
		}
		if len(dead) == 0 {
			break
		}
		for _, v := range dead {
			s.DeleteBlobs(ctx, strings.SplitN(firstKey(v), "/", 2)[0], v)
		}
		after, terr := s.Store.Tombstones(ctx, 200)
		if terr != nil {
			err = terr
			return
		}
		if len(after) >= len(dead) { // no progress: the rest waits for its backend
			left = len(after)
			break
		}
	}
	_, err = s.Store.DropEmptySaves(ctx)
	return
}
