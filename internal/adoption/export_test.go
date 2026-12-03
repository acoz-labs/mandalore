package adoption

import "testing"

// UseTestRemotes lets an external test (one that also migrates a 2.x
// signet, which this package can't import) fetch from file:// remotes,
// with locators rewritten by rewrite, as 2.x's test transport did.
func UseTestRemotes(t *testing.T, rewrite func(string) string) {
	t.Helper()
	testAllowFile, testTransport = true, rewrite
	t.Cleanup(func() { testAllowFile, testTransport = false, nil })
}
