package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Target selects how far a restore goes: the latest point (zero value),
// the last object sealed at or before At, or one exact object.
type Target struct {
	At         time.Time
	Generation string
	Seq        *uint64
	// MaxObject refuses any object larger than this before it is read, so
	// a broken or hostile destination can't exhaust memory; zero means
	// DefaultMaxObject. ObjectLimit gives one from the live database.
	MaxObject int64
}

// DefaultMaxObject bounds an object when no live database gives a better
// bound: a restore after losing the server.
const DefaultMaxObject = int64(8) << 30

// ObjectLimit bounds a stream's objects by its live database: a snapshot
// is the database plus encryption and signing overhead, and a segment is
// smaller. Twice the size plus 64 MiB leaves room for growth since the
// snapshot; without a readable database it is DefaultMaxObject.
func ObjectLimit(live string) int64 {
	info, err := os.Stat(live)
	if err != nil || live == "" {
		return DefaultMaxObject
	}
	return min(2*info.Size()+64<<20, DefaultMaxObject)
}

// maxObject is the bound each store's Get receives. The stores read one
// byte past it to catch an oversized body, so it stops one short of the
// largest int64, where that byte would wrap the bound negative (#300).
func (t Target) maxObject() int64 {
	if t.MaxObject > 0 {
		return min(t.MaxObject, math.MaxInt64-1)
	}
	return DefaultMaxObject
}

// ErrGap is a missing or out-of-order object a restore would have to skip.
var ErrGap = errors.New("backup stream has a gap")

// Restore rebuilds a stream's database from a destination into file,
// which must not exist. It verifies every object it uses (signature,
// chain, place) and never skips one: a gap or a failed object refuses the
// restore and names the last verified point, to rerun with At at or
// before it. It reports the exact point reached.
func Restore(ctx context.Context, store Store, stream string, keys Keys, target Target, file string) (Point, error) {
	var none Point
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		return none, errors.New("restore target already exists")
	}
	names, err := store.List(ctx, stream+"/")
	if err != nil {
		return none, err
	}
	byGen := map[string]map[uint64]string{}
	for _, n := range names {
		s, g, seq, ok := parseName(n)
		if !ok || s != stream {
			continue
		}
		if byGen[g] == nil {
			byGen[g] = map[uint64]string{}
		}
		byGen[g][seq] = n
	}
	var skipped []string
	var gens []string
	for g := range byGen {
		if target.Generation == "" || g == target.Generation {
			gens = append(gens, g)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(gens)))
	for _, g := range gens {
		objects := byGen[g]
		first, ok := objects[0]
		if !ok {
			continue // a generation whose snapshot never arrived
		}
		raw, err := store.Get(ctx, first, target.maxObject())
		if err != nil {
			return none, err
		}
		h, payload, sum, err := open(first, raw, keys.Identities, keys.Verify)
		if err != nil {
			// The newest generation whose snapshot verifies is restored; one
			// that doesn't is reported, never trusted, and never blocks an
			// older one.
			skipped = append(skipped, g+": "+err.Error())
			continue
		}
		if !target.At.IsZero() && h.SealedAt > target.At.UnixNano() {
			continue // this generation starts after the requested time
		}
		p, err := replay(ctx, store, objects, h, payload, sum, keys, target, file)
		p.Skipped = skipped
		return p, err
	}
	if len(skipped) > 0 {
		return Point{Skipped: skipped}, fmt.Errorf("%w: no generation's snapshot verifies", ErrTampered)
	}
	return none, errors.New("no backup generation reaches the requested point")
}

func replay(ctx context.Context, store Store, objects map[uint64]string, snap Header, data []byte, prev string, keys Keys, target Target, file string) (Point, error) {
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return Point{}, err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return Point{}, err
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			// This restore owns only the file it created and SQLite's sidecars.
			for _, suffix := range []string{"", "-wal", "-shm"} {
				os.Remove(file + suffix)
			}
		}
	}()
	if _, err := f.Write(data); err != nil {
		return Point{}, err
	}
	reached := snap
	var last uint64
	for seq := range objects {
		last = max(last, seq)
	}
	for seq := uint64(1); seq <= last; seq++ {
		if target.Seq != nil && reached.Seq >= *target.Seq {
			break
		}
		// Sealed times only grow, so once the point reached is at the
		// requested time, every later object is past it: missing or not.
		if !target.At.IsZero() && reached.SealedAt >= target.At.UnixNano() {
			break
		}
		name, exists := objects[seq]
		if !exists {
			return reached.point(), fmt.Errorf("%w: object %d is missing; the last verified point is %s", ErrGap, seq, describe(reached))
		}
		raw, err := store.Get(ctx, name, target.maxObject())
		if err != nil {
			return reached.point(), err
		}
		h, payload, sum, err := open(name, raw, keys.Identities, keys.Verify)
		if err != nil {
			return reached.point(), fmt.Errorf("%w; the last verified point is %s", err, describe(reached))
		}
		if h.Prev != prev {
			return reached.point(), fmt.Errorf("%w: object %d doesn't follow object %d; the last verified point is %s", ErrGap, seq, seq-1, describe(reached))
		}
		if !target.At.IsZero() && h.SealedAt > target.At.UnixNano() {
			break
		}
		if err := applyFrames(f, h.PageSize, payload); err != nil {
			return reached.point(), err
		}
		reached, prev = h, sum
	}
	if target.Seq != nil && reached.Seq != *target.Seq {
		return reached.point(), fmt.Errorf("object %d isn't in the stream", *target.Seq)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return reached.point(), err
	}
	if err := integrity(ctx, file); err != nil {
		return reached.point(), err
	}
	ok = true
	return reached.point(), nil
}

func describe(h Header) string {
	at := time.Unix(0, h.SealedAt).UTC().Format(time.RFC3339Nano)
	if h.WriteID != "" {
		return fmt.Sprintf("generation %s object %d (write %s, sealed %s)", h.Generation, h.Seq, h.WriteID, at)
	}
	return fmt.Sprintf("generation %s object %d (sealed %s)", h.Generation, h.Seq, at)
}

func readOnly(file string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+(&url.URL{Path: file}).EscapedPath()+"?"+readOnlyQuery)
}

const readOnlyQuery = "mode=ro&_pragma=query_only(1)&_pragma=wal_autocheckpoint(0)"

// integrity runs SQLite's integrity and foreign-key checks on a restored
// database.
func integrity(ctx context.Context, file string) error {
	db, err := readOnly(file)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return err
	}
	var problems []string
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			rows.Close()
			return err
		}
		if msg != "ok" {
			problems = append(problems, msg)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	rows, err = db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	fk := 0
	for rows.Next() {
		fk++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(problems) > 0 || fk > 0 {
		return fmt.Errorf("restored database fails its checks: %s; %d foreign-key violations", strings.Join(problems, "; "), fk)
	}
	return nil
}
