// Package backup is Mandalore 3.0's continuous encrypted backup: daily
// snapshots and WAL segments of each database, signed, chained and
// encrypted on the server, shipped to operator-configured destinations,
// restored and drilled (docs/design/3.0/03-history-and-portability.md;
// docs/changes/283-sqlite-storage/plan.md, PR 4).
package backup

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"

	"filippo.io/age"
)

// FormatVersion is the object format's version.
const FormatVersion = 1

// Kinds of object.
const (
	KindSnapshot = "snapshot"
	KindSegment  = "segment"
)

// Header is an object's plaintext header. It binds the object to its place
// in a stream, so a destination can't swap, reorder or replay objects.
type Header struct {
	Format     int    `json:"format"`
	Stream     string `json:"stream"`
	Generation string `json:"generation"`
	Seq        uint64 `json:"seq"`
	Kind       string `json:"kind"`
	Prev       string `json:"prev"` // SHA-256 of the previous object's plaintext; zeros for object 0
	KeyID      string `json:"key_id"`
	PageSize   uint32 `json:"page_size"`
	// The point the object ends at: the WAL's salts and frame count after
	// it, and the newest write it holds (a signet's; empty for server.db).
	Salt1    uint32 `json:"salt1"`
	Salt2    uint32 `json:"salt2"`
	Frame    uint32 `json:"frame"`
	WriteID  string `json:"write_id,omitempty"`
	WriteAt  int64  `json:"write_at,omitempty"`
	SealedAt int64  `json:"sealed_at"`
}

// Point is where a stream's backup stands: what a restore reaches.
type Point struct {
	Generation string `json:"generation"`
	Seq        uint64 `json:"seq"`
	WriteID    string `json:"write_id,omitempty"`
	WriteAt    int64  `json:"write_at,omitempty"`
	SealedAt   int64  `json:"sealed_at"`
	// Skipped lists newer generations a restore passed over because their
	// snapshot failed verification.
	Skipped []string `json:"skipped_generations,omitempty"`
}

func (h Header) point() Point {
	return Point{Generation: h.Generation, Seq: h.Seq, WriteID: h.WriteID, WriteAt: h.WriteAt, SealedAt: h.SealedAt}
}

var zeroHash = strings.Repeat("0", 64)

// KeyID names a verification key: the first 16 hex digits of its SHA-256.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// ObjectName is where an object lives at a destination. It carries only
// the stream, generation and sequence number.
func ObjectName(stream, generation string, seq uint64) string {
	return stream + "/" + generation + "/" + fmt.Sprintf("%020d", seq) + ".age"
}

var objectName = regexp.MustCompile(`^([a-z][a-z0-9-]{0,62})/(g[0-9]{20}-[0-9a-f]{16})/([0-9]{20})\.age$`)

func parseName(name string) (stream, generation string, seq uint64, ok bool) {
	m := objectName.FindStringSubmatch(name)
	if m == nil {
		return "", "", 0, false
	}
	n, err := strconv.ParseUint(m[3], 10, 64)
	return m[1], m[2], n, err == nil
}

// seal builds an object: header, payload and signature, encrypted to the
// recipients. It returns the ciphertext and the plaintext's hash, which
// the next object names as its predecessor.
func seal(h Header, payload []byte, key ed25519.PrivateKey, recipients []age.Recipient) ([]byte, string, error) {
	h.Format, h.KeyID = FormatVersion, KeyID(key.Public().(ed25519.PublicKey))
	raw, err := json.Marshal(h)
	if err != nil {
		return nil, "", err
	}
	var plain bytes.Buffer
	var n [8]byte
	binary.BigEndian.PutUint32(n[:4], uint32(len(raw)))
	plain.Write(n[:4])
	plain.Write(raw)
	binary.BigEndian.PutUint64(n[:], uint64(len(payload)))
	plain.Write(n[:])
	plain.Write(payload)
	digest := sha256.Sum256(plain.Bytes())
	plain.Write(ed25519.Sign(key, digest[:]))
	sum := sha256.Sum256(plain.Bytes())
	var out bytes.Buffer
	w, err := age.Encrypt(&out, recipients...)
	if err != nil {
		return nil, "", err
	}
	if _, err := w.Write(plain.Bytes()); err != nil {
		return nil, "", err
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return out.Bytes(), hex.EncodeToString(sum[:]), nil
}

// ErrTampered is any object that fails decryption, its signature, or its
// binding to the name it was stored under.
var ErrTampered = errors.New("backup object failed verification")

// open decrypts and verifies one object stored under name: age's
// authenticated stream (so a truncated object fails), a signature by one
// of the verification keys, and a header that matches the name. It
// returns the header, payload and plaintext hash.
func open(name string, ciphertext []byte, identities []age.Identity, keys map[string]ed25519.PublicKey) (Header, []byte, string, error) {
	var h Header
	fail := func(why string) (Header, []byte, string, error) {
		return h, nil, "", fmt.Errorf("%w: %s: %s", ErrTampered, path.Base(name), why)
	}
	r, err := age.Decrypt(bytes.NewReader(ciphertext), identities...)
	if err != nil {
		return fail("cannot decrypt")
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		return fail("truncated or altered ciphertext")
	}
	if len(plain) < 4+8+ed25519.SignatureSize {
		return fail("too short")
	}
	hl := int(binary.BigEndian.Uint32(plain))
	if hl <= 0 || 4+hl+8 > len(plain)-ed25519.SignatureSize {
		return fail("malformed header")
	}
	if err := json.Unmarshal(plain[4:4+hl], &h); err != nil {
		return fail("malformed header")
	}
	pl := binary.BigEndian.Uint64(plain[4+hl:])
	body := plain[4+hl+8 : len(plain)-ed25519.SignatureSize]
	if uint64(len(body)) != pl {
		return fail("payload length mismatch")
	}
	key, ok := keys[h.KeyID]
	if !ok {
		return fail("signed by an unknown key")
	}
	digest := sha256.Sum256(plain[:len(plain)-ed25519.SignatureSize])
	if !ed25519.Verify(key, digest[:], plain[len(plain)-ed25519.SignatureSize:]) {
		return fail("bad signature")
	}
	stream, gen, seq, ok := parseName(name)
	if !ok || h.Format != FormatVersion || h.Stream != stream || h.Generation != gen || h.Seq != seq {
		return fail("header doesn't match its name")
	}
	if (seq == 0) != (h.Kind == KindSnapshot) || (seq == 0) != (h.Prev == zeroHash) {
		return fail("kind or predecessor doesn't fit its place")
	}
	sum := sha256.Sum256(plain)
	return h, body, hex.EncodeToString(sum[:]), nil
}
