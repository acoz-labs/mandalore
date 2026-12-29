package sqlstore

import (
	"database/sql/driver"
	"errors"
	"sync/atomic"
)

// listingFails, for tests, makes the descriptor listing fail, as running
// out of descriptors does.
var listingFails atomic.Bool

var errListingFails = errors.New("descriptor listing failed (test)")

// FailDescriptorListing makes the descriptor listing fail until restore is
// called, for other packages' tests of a database that can't be armed.
func FailDescriptorListing() (restore func()) {
	listingFails.Store(true)
	return func() { listingFails.Store(false) }
}

// beforeConnectAt is SetBeforeConnect's hook.
var beforeConnectAt func(path string)

// SetBeforeConnect runs f with the database's path in every pool
// connection's open, after the guard's look and before SQLite opens
// anything, until restore is called; for other packages' tests of a file
// changed during an open. Set it while no connection opens.
func SetBeforeConnect(f func(path string)) (restore func()) {
	beforeConnectAt = f
	return func() { beforeConnectAt = nil }
}

// driverOpen is SQLite's open, as the guard calls it; tests replace it to
// make an open fail with an error of their choosing.
var driverOpen = func(dsn string) (driver.Conn, error) { return sqliteDriver.Open(dsn) }

// lstatFile is the lstat the guard's and the check's looks at the paths use
// (lstatKnown); tests replace it to make lstat fail with something other
// than "not found".
var lstatFile = lstatID

// duringCopy, for tests, runs in each try at a copy of a leftover file, once
// it is written and before the source is looked at again.
var duringCopy func(name string)

// afterFailedOpenAt is SetAfterFailedOpen's hook.
var afterFailedOpenAt func(path string, err error)

// SetAfterFailedOpen runs f with the database's path and SQLite's error
// whenever SQLite's own open fails inside the guard, until restore is
// called; for other packages' tests that must know an open failed there
// (#465). Set it while no connection opens.
func SetAfterFailedOpen(f func(path string, err error)) (restore func()) {
	afterFailedOpenAt = f
	return func() { afterFailedOpenAt = nil }
}

// FailLeftoverCopies makes every copy of a leftover file fail, as a full disk
// does, until restore is called.
func FailLeftoverCopies() (restore func()) {
	was := freeSpace
	freeSpace = func(string) (uint64, error) { return 0, nil }
	return func() { freeSpace = was }
}
