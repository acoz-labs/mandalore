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

// lstatFile is the lstat a failed open's look at the paths uses; tests
// replace it to make lstat fail with something other than "not found".
var lstatFile = lstatID
