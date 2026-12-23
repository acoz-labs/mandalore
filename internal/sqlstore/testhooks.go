package sqlstore

import (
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
