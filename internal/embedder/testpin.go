package embedder

import "testing"

// PinEmbeddingGemmaForTest makes a synthetic model file with hash sha count
// as embeddinggemma-300M Q8_0 until the returned restore runs, since no test
// can make a file with the real hash. It is for tests only: it panics
// outside a test binary. It lives here, not in a _test.go file, because
// other packages' tests (the server's) need it too.
func PinEmbeddingGemmaForTest(sha string) (restore func()) {
	if !testing.Testing() {
		panic("embedder: PinEmbeddingGemmaForTest outside a test binary")
	}
	gemmaSHA256.Store(sha)
	return func() { gemmaSHA256.Store(EmbeddingGemmaSHA256) }
}
