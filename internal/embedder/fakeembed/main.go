// Command fakeembed stands in for llama-server in tests: it takes the same
// arguments, listens where --host says (a Unix socket when it ends in
// .sock), checks LLAMA_API_KEY, and answers /health and /v1/embeddings
// with deterministic vectors. A JSON file beside the binary (BINARY.mode)
// picks a failure: {"mode": "tcp" | "exit" | "crash-after" | "hang" |
// "dims" | "redirect" | "unhealthy", "n": N, "record": FILE}. With
// "record", it writes its argv and environment variable names to FILE.
// Nothing here downloads or runs a model.
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

type mode struct {
	Mode   string `json:"mode"`
	N      int    `json:"n"`
	Record string `json:"record"`
}

func main() {
	var m mode
	if raw, err := os.ReadFile(os.Args[0] + ".mode"); err == nil {
		json.Unmarshal(raw, &m)
	}
	if m.Record != "" {
		var names []string
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			names = append(names, name)
		}
		raw, _ := json.Marshal(map[string]any{"argv": os.Args, "env": names, "pid": os.Getpid()})
		os.WriteFile(m.Record, raw, 0600)
	}
	if m.Mode == "exit" {
		os.Exit(1)
	}
	host := ""
	for i, a := range os.Args {
		if a == "--host" && i+1 < len(os.Args) {
			host = os.Args[i+1]
		}
	}
	var ln net.Listener
	var err error
	if strings.HasSuffix(host, ".sock") && m.Mode != "tcp" {
		ln, err = net.Listen("unix", host)
	} else {
		// An old build: it reads the socket path as an address and fails,
		// or listens on TCP. Either way no socket appears.
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		os.Exit(2)
	}
	key := os.Getenv("LLAMA_API_KEY")
	start := time.Now()
	var served atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if m.Mode == "unhealthy" && time.Since(start) > time.Duration(m.N)*time.Millisecond {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch m.Mode {
		case "hang":
			time.Sleep(time.Hour)
		case "redirect":
			http.Redirect(w, r, "http://example.com/v1/embeddings", http.StatusFound)
			return
		}
		var in struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if m.Mode == "crash-after" && served.Add(1) > int64(m.N) {
			os.Exit(3)
		}
		dims := 1024
		if m.Mode == "dims" {
			dims = 512
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		var data []item
		for i, text := range in.Input {
			data = append(data, item{i, vector(text, dims)})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	http.Serve(ln, mux)
}

// vector is a deterministic pseudo-embedding: texts sharing words get
// similar vectors, so a fake search ranks something.
func vector(text string, dims int) []float64 {
	v := make([]float64, dims)
	for _, w := range strings.Fields(strings.ToLower(text)) {
		h := sha256.Sum256([]byte(strings.Trim(w, ".,?!:;")))
		for i := 0; i < 8; i++ {
			v[int(binary.BigEndian.Uint32(h[i*4:]))%dims] += 1
		}
	}
	v[0] += 0.01 // never zero
	var s float64
	for _, x := range v {
		s += x * x
	}
	for i := range v {
		v[i] /= math.Sqrt(s)
	}
	return v
}
