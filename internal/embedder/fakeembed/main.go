// Command fakeembed stands in for llama-server in tests: it takes the same
// arguments, listens where --host says (a Unix socket when it ends in
// .sock), checks LLAMA_API_KEY, and answers /health and /v1/embeddings
// with deterministic vectors, 768 values under --pooling mean (as
// embeddinggemma) and 1024 otherwise. A JSON file beside the binary
// (BINARY.mode) picks a failure: {"mode": "tcp" | "exit" | "crash-after" |
// "hang" | "dims" | "redirect" | "unhealthy", "n": N, "record": FILE}. With
// "record", it writes its argv and environment variable names to FILE.
// The meaning gate's tests (#478) use these fields too, read again at every
// request so a test can change them mid-run:
//   - "dims": the vectors' length;
//   - "vectors": a JSON file mapping an exact input text to its vector;
//   - "delay_ms": wait this long before answering embeddings;
//   - "slow_start_ms": answer /health 503 until this long after start;
//   - "refuse_over": answer an input longer than this many bytes with
//     llama.cpp b12909's too-long refusal (HTTP 500);
//   - "fail_text", "fail_status", "fail_times": a request with an input
//     containing fail_text fails, fail_times times (0: always), with
//     fail_status, or by closing the connection (-1) or hanging past the
//     client's timeout (0);
//   - "inputs": append every input received, one JSON string a line.
//
// Nothing here downloads or runs a model.
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type mode struct {
	Mode        string `json:"mode"`
	N           int    `json:"n"`
	Record      string `json:"record"`
	Dims        int    `json:"dims"`
	Vectors     string `json:"vectors"`
	DelayMS     int    `json:"delay_ms"`
	SlowStartMS int    `json:"slow_start_ms"`
	RefuseOver  int    `json:"refuse_over"`
	FailText    string `json:"fail_text"`
	FailStatus  int    `json:"fail_status"`
	FailTimes   int    `json:"fail_times"`
	Inputs      string `json:"inputs"`
}

// current reads the mode file again.
func current() mode {
	var m mode
	if raw, err := os.ReadFile(os.Args[0] + ".mode"); err == nil {
		json.Unmarshal(raw, &m)
	}
	return m
}

func main() {
	m := current()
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
	host, pooling := "", ""
	for i, a := range os.Args {
		if a == "--host" && i+1 < len(os.Args) {
			host = os.Args[i+1]
		}
		if a == "--pooling" && i+1 < len(os.Args) {
			pooling = os.Args[i+1]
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
	var served, failed atomic.Int64
	var inputs sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		m := current()
		if m.Mode == "unhealthy" && time.Since(start) > time.Duration(m.N)*time.Millisecond ||
			time.Since(start) < time.Duration(m.SlowStartMS)*time.Millisecond {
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
		m := current()
		if m.Inputs != "" {
			inputs.Lock()
			if f, err := os.OpenFile(m.Inputs, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600); err == nil {
				for _, text := range in.Input {
					line, _ := json.Marshal(text)
					f.Write(append(line, '\n'))
				}
				f.Close()
			}
			inputs.Unlock()
		}
		time.Sleep(time.Duration(m.DelayMS) * time.Millisecond)
		for _, text := range in.Input {
			if m.RefuseOver > 0 && len(text) > m.RefuseOver {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"error":{"code":500,"message":"input (%d tokens) is too large to process. increase the physical batch size (current batch size: 2048)","type":"server_error"}}`, len(text))
				return
			}
			if m.FailText != "" && strings.Contains(text, m.FailText) && (m.FailTimes == 0 || failed.Add(1) <= int64(m.FailTimes)) {
				switch m.FailStatus {
				case 0:
					time.Sleep(time.Hour)
				case -1:
					// A lost connection: closed with no answer.
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							conn.Close()
							return
						}
					}
				}
				w.WriteHeader(m.FailStatus)
				return
			}
		}
		dims := 1024
		if pooling == "mean" {
			dims = 768
		}
		if m.Dims > 0 {
			dims = m.Dims
		}
		if m.Mode == "dims" {
			dims = 512
		}
		var fixed map[string][]float64
		if m.Vectors != "" {
			if raw, err := os.ReadFile(m.Vectors); err == nil {
				json.Unmarshal(raw, &fixed)
			}
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		var data []item
		for i, text := range in.Input {
			if v, ok := fixed[text]; ok {
				data = append(data, item{i, v})
				continue
			}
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
