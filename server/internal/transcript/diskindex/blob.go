package diskindex

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	blobMagic  = "PBLB"
	blobHeader = 48 // magic(4) version(1) reserved(3) digest(32) length(8)
)

// ErrCorrupt is returned when stored bytes fail their envelope or content digest.
var ErrCorrupt = errors.New("diskindex: corrupt data")

// BlobRef locates a content-addressed blob: the SHA-256 of its payload and the
// byte range inside the digest-named object file.
type BlobRef struct {
	digest [32]byte
	offset int64
	length int64
}

// NewBlobRef makes a reference from stored fields.
func NewBlobRef(digest []byte, offset, length int64) (BlobRef, error) {
	if len(digest) != 32 || offset < blobHeader || length < 0 {
		return BlobRef{}, errors.New("diskindex: invalid blob reference")
	}
	var r BlobRef
	copy(r.digest[:], digest)
	r.offset, r.length = offset, length
	return r, nil
}

func (r BlobRef) Valid() bool    { return r.length >= 0 && r.offset == blobHeader }
func (r BlobRef) Digest() []byte { return append([]byte(nil), r.digest[:]...) }
func (r BlobRef) DigestHex() string {
	return hex.EncodeToString(r.digest[:])
}
func (r BlobRef) Offset() int64 { return r.offset }
func (r BlobRef) Length() int64 { return r.length }

func (s *Store) blobPath(digest [32]byte) string {
	hex := hex.EncodeToString(digest[:])
	return filepath.Join(s.dir, "blobs", hex[:2], hex)
}

// PutBlob stores data content-addressed by its SHA-256. Identical content shares
// one object file. The returned reference points straight at the payload bytes.
func (s *Store) PutBlob(data []byte) (BlobRef, error) {
	if int64(len(data)) > maxPayloadLen {
		return BlobRef{}, errors.New("diskindex: blob too large")
	}
	digest := sha256.Sum256(data)
	ref := BlobRef{digest: digest, offset: blobHeader, length: int64(len(data))}
	path := s.blobPath(digest)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := validBlobFile(path, digest, int64(len(data))); ok {
		touchLocked(path, s.now())
		return ref, nil
	}
	old, _ := fileSize(path)
	buf := make([]byte, blobHeader+len(data))
	copy(buf[:4], blobMagic)
	buf[4] = 1
	copy(buf[8:40], digest[:])
	binary.LittleEndian.PutUint64(buf[40:48], uint64(len(data)))
	copy(buf[blobHeader:], data)
	if err := writeAtomic(path, buf); err != nil {
		return BlobRef{}, err
	}
	_ = os.Chtimes(path, s.now(), s.now())
	s.adjustLocked(int64(len(buf)) - old)
	if err := s.evictLocked(); err != nil {
		return BlobRef{}, err
	}
	return ref, nil
}

func validBlobFile(path string, digest [32]byte, size int64) (int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != blobHeader+size {
		return 0, false
	}
	var hdr [blobHeader]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return 0, false
	}
	if string(hdr[:4]) != blobMagic || hdr[4] != 1 {
		return 0, false
	}
	if string(hdr[8:40]) != string(digest[:]) || int64(binary.LittleEndian.Uint64(hdr[40:48])) != size {
		return 0, false
	}
	return st.Size(), true
}

// ReadBlob reads exactly the referenced byte range with one seek: a fixed header
// read and one ReadAt of the payload. Content integrity is verified against the
// digest in O(length) memory work without rescanning the file.
func (s *Store) ReadBlob(ref BlobRef) ([]byte, error) {
	if !ref.Valid() {
		return nil, errors.New("diskindex: invalid blob reference")
	}
	path := s.blobPath(ref.digest)
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	corrupt := func(err error) ([]byte, error) {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return corrupt(ErrCorrupt)
	}
	var hdr [blobHeader]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return corrupt(ErrCorrupt)
	}
	if string(hdr[:4]) != blobMagic || hdr[4] != 1 ||
		string(hdr[8:40]) != string(ref.digest[:]) ||
		int64(binary.LittleEndian.Uint64(hdr[40:48])) != ref.length ||
		st.Size() < ref.offset+ref.length {
		return corrupt(ErrCorrupt)
	}
	out := make([]byte, int(ref.length))
	if _, err := f.ReadAt(out, ref.offset); err != nil && err != io.EOF {
		return corrupt(err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(out); string(sum[:]) != string(ref.digest[:]) {
		s.removeBlobLocked(path)
		return nil, ErrCorrupt
	}
	touchLocked(path, s.now())
	return out, nil
}

func (s *Store) removeBlobLocked(path string) {
	if n, err := fileSize(path); err == nil {
		if os.Remove(path) == nil {
			s.adjustLocked(-n)
		}
	}
}

func blobRefString(r BlobRef) string {
	return fmt.Sprintf("%s:%d:%d", r.DigestHex(), r.offset, r.length)
}
