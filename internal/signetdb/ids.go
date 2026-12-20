package signetdb

import (
	"crypto/rand"
	"encoding/binary"
	"time"
)

// Crockford's base32 in lowercase, as ULIDs spell it.
const crockford = "0123456789abcdefghjkmnpqrstvwxyz"

// prefixes name the type of a new ID (docs/design/3.0/01-data-model.md);
// "signet" names a new signet.
var prefixes = map[string]bool{"rec": true, "rev": true, "att": true, "blk": true,
	"chc": true, "cit": true, "job": true, "prp": true, "wr": true, "signet": true, "mig": true,
	// Versions that steps 7 and 11 still make, with "blk" IDs, when they
	// upgrade a signet from 3.x (#312 PR 3).
	"pv": true, "bv": true,
	// Attachment versions (#330 PR 2).
	"av": true,
	// Chain-code captures (#330 PR 5).
	"cap": true,
	// Adoption runs and source settings revisions (#349 PR 1).
	"run": true, "asr": true,
	// Record links and their events (#392).
	"lnk": true, "lev": true,
	// Chain-code hide and unhide events (#415).
	"chh": true}

// NewID returns "<prefix>-<ULID in lowercase>": 48 bits of milliseconds and
// 80 random bits. It panics on an unknown prefix, a programming error.
func NewID(prefix string) string {
	if !prefixes[prefix] {
		panic("signetdb: unknown ID prefix " + prefix)
	}
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixMilli())<<16)
	if _, err := rand.Read(b[6:]); err != nil {
		panic(err)
	}
	// 128 bits as 26 base32 digits, most significant first (2 + 25×5 bits).
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return prefix + "-" + string(out)
}
