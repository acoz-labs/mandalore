package embedder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Judge asks a chat-completions endpoint and takes only a clear yes as
// yes; any malformed or failed answer is an error.
func TestJudge(t *testing.T) {
	var reply string
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in chatRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Messages) != 2 ||
			in.MaxTokens > 2 || in.Temperature != 0 || !strings.Contains(in.Messages[1].Content, "the prompt") || !strings.Contains(in.Messages[1].Content, "the note") ||
			len(in.Messages[1].Content) > JudgePromptBytes+JudgeNoteBytes+100 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(status)
		w.Write([]byte(reply))
	}))
	defer srv.Close()
	c, err := EndpointClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(body string, code int) (bool, error) {
		reply, status = body, code
		return c.Judge(context.Background(), "the prompt", "the note")
	}
	one := func(content string) string {
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}}})
		return string(b)
	}
	for content, want := range map[string]bool{"yes": true, "Yes.": true, " YES\n": true, "no": false, "No.": false, "yesterday": false, "yes, but": false, "": false} {
		if got, err := ask(one(content), 200); err != nil || got != want {
			t.Errorf("%q: %v %v", content, got, err)
		}
	}
	// A long prompt and note are cut to the budget, not refused.
	reply, status = one("yes"), 200
	if got, err := c.Judge(context.Background(), "the prompt "+strings.Repeat("é", 4000), "the note "+strings.Repeat("x", 8192)); err != nil || !got {
		t.Errorf("a long note: %v %v", got, err)
	}
	if clip("aé", 2) != "a" || clip("abc", 5) != "abc" {
		t.Error("clip cuts inside a rune")
	}
	two := `{"choices":[{"message":{"content":"yes"}},{"message":{"content":"yes"}}]}`
	for name, c := range map[string]struct {
		body string
		code int
	}{"HTTP 500": {one("yes"), 500}, "not JSON": {"yes", 200}, "two choices": {two, 200}, "no choices": {`{"choices":[]}`, 200}} {
		if got, err := ask(c.body, c.code); err == nil || got {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
}

// The second stage runs under the embedder's supervision in its own
// private directory, served for chat completions rather than embeddings.
func TestJudgeSupervisor(t *testing.T) {
	if _, err := NewJudgeSupervisor(nil, shortDir(t)); err == nil {
		t.Error("a second stage with no model")
	}
	dir := shortDir(t)
	s, err := NewJudgeSupervisor(&Config{Binary: "/bin/false", Model: "/m.gguf", ModelSHA256: strings.Repeat("a", 64)}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.socket != filepath.Join(dir, "judge", "judge.sock") {
		t.Errorf("socket %s", s.socket)
	}
	args := s.args()
	if slices.Contains(args, "--embedding") || slices.Contains(args, "--pooling") || !slices.Contains(args, "--offline") || !slices.Contains(args, s.socket) {
		t.Errorf("args %v", args)
	}
	embed, err := NewSupervisor(&Config{Binary: "/bin/false", Model: "/m.gguf", ModelSHA256: strings.Repeat("a", 64)}, dir)
	if err != nil || embed.socket == s.socket {
		t.Errorf("the embedder and the second stage share a socket: %v", err)
	}
}
