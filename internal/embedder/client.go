package embedder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits on one embedding request.
const (
	// BatchSize is how many texts one request carries; the worker checks
	// for waiting prompt lookups between requests.
	BatchSize = 2
	// maxResponse bounds a response body: two 1024-dimension vectors as
	// JSON are well under 100 KiB.
	maxResponse = 1 << 20
	// requestTimeout bounds one request, so a hung model can't hold a
	// worker or a lookup.
	requestTimeout = 30 * time.Second
)

// ErrUnavailable means the embedder can't answer now; callers fall back to
// keyword search.
var ErrUnavailable = errors.New("embedder unavailable")

// Client calls a compatible /v1/embeddings over a Unix socket or loopback.
// It follows no redirects and checks every vector before returning it.
type Client struct {
	http *http.Client
	base string
	key  string
}

func newClient(dial func(ctx context.Context) (net.Conn, error), base, key string) *Client {
	t := &http.Transport{
		DialContext:           func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		Proxy:                 nil,
		MaxIdleConns:          2,
		IdleConnTimeout:       time.Minute,
		ResponseHeaderTimeout: requestTimeout,
		DisableCompression:    true,
	}
	return &Client{
		http: &http.Client{Transport: t, Timeout: requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("embedder redirect refused")
		}},
		base: base,
		key:  key,
	}
}

// unixClient talks to a server listening on socket.
func unixClient(socket, key string) *Client {
	var d net.Dialer
	return newClient(func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, "unix", socket) }, "http://embedder", key)
}

// EndpointClient talks to a configured endpoint. An http endpoint's host is
// resolved at every dial and must be a loopback address.
func EndpointClient(raw string) (*Client, error) {
	e, err := parseEndpoint(raw)
	if err != nil {
		return nil, err
	}
	if e.socket != "" {
		// Any local user could create a socket in a shared directory while
		// the operator's server is down; only one the server's own user owns
		// gets the signet's text, checked at every connection.
		var d net.Dialer
		return newClient(func(ctx context.Context) (net.Conn, error) {
			if err := ownSocket(e.socket); err != nil {
				return nil, err
			}
			return d.DialContext(ctx, "unix", e.socket)
		}, "http://embedder", ""), nil
	}
	var d net.Dialer
	return newClient(func(ctx context.Context) (net.Conn, error) {
		addr, err := loopbackAddr(ctx, net.DefaultResolver.LookupIPAddr, e.host, e.port)
		if err != nil {
			return nil, err
		}
		return d.DialContext(ctx, "tcp", addr)
	}, "http://embedder", ""), nil
}

// Health reports whether the server answers /health with 200.
func (c *Client) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("embedder health: HTTP %d", resp.StatusCode)
	}
	return nil
}

type embedRequest struct {
	Input []string `json:"input"`
	Model string   `json:"model,omitempty"`
}

type embedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
}

// Embed returns one unit-length vector per text, in order. Any error means
// no vectors: a short, long, non-finite or zero vector refuses the whole
// response.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(embedRequest{Input: texts})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: HTTP %d", ErrUnavailable, resp.StatusCode)
	}
	if len(raw) > maxResponse {
		return nil, errors.New("embedder response too large")
	}
	var r embedResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, errors.New("embedder response isn't embeddings JSON")
	}
	if len(r.Data) != len(texts) {
		return nil, fmt.Errorf("embedder returned %d vectors for %d texts", len(r.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, d := range r.Data {
		if d.Index < 0 || d.Index >= len(texts) || out[d.Index] != nil {
			return nil, errors.New("embedder response indexes don't match the input")
		}
		v, err := unit(d.Embedding)
		if err != nil {
			return nil, err
		}
		out[d.Index] = v
	}
	return out, nil
}

// unit checks a vector's length and values and scales it to unit length,
// so a dot product is the cosine.
func unit(v []float64) ([]float32, error) {
	if len(v) != Dimensions {
		return nil, fmt.Errorf("embedder returned %d dimensions, want %d", len(v), Dimensions)
	}
	var sum float64
	for _, x := range v {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, errors.New("embedder returned a non-finite value")
		}
		sum += x * x
	}
	if sum == 0 {
		return nil, errors.New("embedder returned a zero vector")
	}
	n := math.Sqrt(sum)
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(x / n)
	}
	return out, nil
}

// Query embeds a search query with the model's retrieval instruction.
func (c *Client) Query(ctx context.Context, query string) ([]float32, error) {
	v, err := c.Embed(ctx, []string{QueryInstruction + query})
	if err != nil {
		return nil, err
	}
	return v[0], nil
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens"`
	Temperature float64       `json:"temperature"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
}

// judgeInstruction is the second stage's whole instruction: one word back.
const judgeInstruction = "You decide whether a stored note answers a user's message. Reply with exactly one word: yes or no."

// Judge asks a chat-completions model (the fitted gate's second stage)
// whether text answers prompt. Anything but a clear yes is no, and so is
// any error: the caller treats an error as no as well, so the hook stays
// quiet rather than guess.
func (c *Client) Judge(ctx context.Context, prompt, text string) (bool, error) {
	// Within one slot's context: a longer question is cut, not refused, so
	// a long note isn't always a no.
	prompt, text = clip(prompt, JudgePromptBytes), clip(text, JudgeNoteBytes)
	body, err := json.Marshal(chatRequest{Messages: []chatMessage{
		{Role: "system", Content: judgeInstruction},
		{Role: "user", Content: "Message:\n" + prompt + "\n\nNote:\n" + text + "\n\nDoes the note answer the message?"},
	}, MaxTokens: 2, Temperature: 0})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK || len(raw) > maxResponse {
		return false, fmt.Errorf("%w: HTTP %d", ErrUnavailable, resp.StatusCode)
	}
	var r chatResponse
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Choices) != 1 {
		return false, errors.New("the second stage's response isn't one chat completion")
	}
	// "Yes", "yes." and the like; "yesterday" or "yes, but" are not a yes.
	return strings.Trim(strings.ToLower(r.Choices[0].Message.Content), " \t\n.!") == "yes", nil
}

// The second stage's input budget, in bytes: together about 1,500 tokens
// of English at worst, inside JudgeContext with the instruction.
const (
	JudgePromptBytes = 2048
	JudgeNoteBytes   = 4096
)

// clip cuts s to at most n bytes at a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
