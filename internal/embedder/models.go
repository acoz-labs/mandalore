package embedder

import "sync/atomic"

// Model is one embedding model's fixed settings. The server knows two, and
// picks one by the model file's SHA-256 (Config.Settings): nothing in the
// configuration can set these.
type Model struct {
	// Name is the model as messages name it.
	Name string
	// Dimensions is the length of every vector it returns.
	Dimensions int
	// Context is each llama-server slot's context, in tokens; Slots is how
	// many slots it runs (--parallel).
	Context, Slots int
	// Pooling is llama-server's --pooling.
	Pooling string
	// QueryPrefix goes in front of a query, RecordPrefix in front of a
	// stored item's text.
	QueryPrefix, RecordPrefix string
	// Cuts are the byte lengths an item's prefixed text is cut to, in
	// order: always to the first, then to each next one only when the model
	// refuses the text as too long (TooLong). None: the text is sent as it
	// is, and a refusal parks it.
	Cuts []int
}

// The two models' file hashes: Qwen3-Embedding-0.6B Q8_0, which
// bin/fetch-embedder fetches by default, and embeddinggemma-300M Q8_0
// (ggml-org/embeddinggemma-300M-GGUF), the meaning gate's model.
const (
	Qwen3SHA256          = "06507c7b42688469c4e7298b0a1e16deff06caf291cf0a5b278c308249c3e439"
	EmbeddingGemmaSHA256 = "b5ce9d77a3fc4b3b39ccb5643c36777911cc4eb46a66962eadfa3f5f60490d63"
)

var (
	// Qwen3 is the model the server was built for: 1024 dimensions,
	// last-token pooling, context 8192, its retrieval instruction on
	// queries only. Every model but EmbeddingGemma gets these settings,
	// as every model did before 4.1 (#478).
	Qwen3 = Model{Name: "Qwen3-Embedding-0.6B", Dimensions: 1024, Context: 8192, Slots: 3, Pooling: "last", QueryPrefix: QueryInstruction}
	// EmbeddingGemma is embeddinggemma-300M Q8_0 as the meaning gate's
	// thresholds were measured with it (#478): mean pooling, context 2048,
	// both prompts the model card gives, records cut at 7,000 bytes, then
	// 4,000, then 2,500. It runs four slots: llama.cpp b12909 aborts at
	// start with this model and --parallel 3, and two slots would let the
	// worker's two-item batches hold every slot while a prompt waits.
	EmbeddingGemma = Model{Name: "embeddinggemma-300M Q8_0", Dimensions: 768, Context: 2048, Slots: 4, Pooling: "mean",
		QueryPrefix: "task: search result | query: ", RecordPrefix: "title: none | text: ", Cuts: []int{7000, 4000, 2500}}
)

// Settings is the configured model's settings: EmbeddingGemma for a
// supervised model whose model_sha256 is its pinned hash (checked against
// the file before every start), Qwen3 for anything else, endpoints
// included, whose model can't be checked.
func (c Config) Settings() Model {
	if c.IsEmbeddingGemma() {
		return EmbeddingGemma
	}
	return Qwen3
}

// IsEmbeddingGemma reports whether c is a supervised embeddinggemma-300M
// Q8_0: model_sha256 is its pinned hash, which the supervisor checks against
// the file before every start. An endpoint never is.
func (c Config) IsEmbeddingGemma() bool {
	return c.Supervised() && c.ModelSHA256 == gemmaSHA256.Load().(string)
}

// gemmaSHA256 is EmbeddingGemmaSHA256 except in tests, which can't make a
// file with that hash (PinEmbeddingGemmaForTest).
var gemmaSHA256 atomic.Value

func init() { gemmaSHA256.Store(EmbeddingGemmaSHA256) }

// PinEmbeddingGemmaForTest makes a synthetic model file with hash sha count
// as embeddinggemma until the returned restore runs. Only tests call it:
// embedtest.PinEmbeddingGemma wraps it.
func PinEmbeddingGemmaForTest(sha string) (restore func()) {
	gemmaSHA256.Store(sha)
	return func() { gemmaSHA256.Store(EmbeddingGemmaSHA256) }
}

// ItemText is the text the model embeds for an item's text at cut step
// (0, then 1, … after each too-long refusal): the record prefix and the
// text, cut at a rune boundary to Cuts[step] bytes, prefix included. ok is
// false past the last cut. A model without cuts embeds the text as it is,
// at step 0 only.
func (m Model) ItemText(text string, step int) (string, bool) {
	if len(m.Cuts) == 0 {
		return text, step == 0
	}
	if step >= len(m.Cuts) {
		return "", false
	}
	return clip(m.RecordPrefix+text, m.Cuts[step]), true
}

// QueryText is the text the model embeds for a query.
func (m Model) QueryText(query string) string { return m.QueryPrefix + query }

// Clip cuts s to at most n bytes at a rune boundary.
func Clip(s string, n int) string { return clip(s, n) }
