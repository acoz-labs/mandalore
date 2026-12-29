package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"filippo.io/age"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// This exercises the compiled executable and the actual Streamable HTTP server,
// not just run() or an in-memory transport. No provider/model is involved.
func TestCompiledCLIAndServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	base := t.TempDir()
	binary := filepath.Join(base, "mandalore")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, output)
	}
	cwd := filepath.Join(base, "unrelated-project")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	invoke := func(input string, wantCode int, args ...string) api.Envelope {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = cwd
		// A 2.x binding in the environment selects nothing in 3.0.
		cmd.Env = append(os.Environ(), "MANDALORE_BINDING="+filepath.Join(base, "absent.json"))
		cmd.Stdin = strings.NewReader(input)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantCode || stderr.Len() != 0 {
			t.Fatalf("%v: exit: %v, stderr: %s, stdout: %s", args, err, stderr.String(), stdout.String())
		}
		var out api.Envelope
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("JSON: %v: %s", err, stdout.String())
		}
		return out
	}
	database := filepath.Join(base, "cli", "signet.db")
	created := invoke("", 0, "signet", "create", "--to", database, "--name", "Example", "--device-label", "Test")
	config := filepath.Join(base, "cli.json")
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "https://memory.example.com", "state_dir": filepath.Join(base, "cli-state"), "owner": map[string]string{"name": "Example"},
		"signets": []map[string]string{{"slug": "primary", "database": database, "signet_id": created.Result.(map[string]any)["signet_id"].(string)}}})
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	first := invoke(`{"kind":"fact","summary":"Project name","body":"Copper Finch","basis":"user-direction","reason":"Confirmed"}`, 0, "call", "memory_remember", "--config", config)
	data, _ := json.Marshal(first.Result)
	var receipt api.Receipt
	if err := json.Unmarshal(data, &receipt); err != nil || !receipt.DurableLocally {
		t.Fatal(receipt, err)
	}
	correction, _ := json.Marshal(map[string]any{"kind": "fact", "summary": "Project name", "body": "Silver Heron", "basis": "user-direction", "reason": "Renamed", "record_id": receipt.RecordID, "supersedes": []string{receipt.ID}})
	invoke(string(correction), 0, "call", "memory_remember", "--config", config)
	before := treeDigest(t, filepath.Dir(database))
	recall := invoke(`{}`, 0, "call", "memory_recall", "--config", config, "--read-only")
	data, _ = json.Marshal(recall.Result)
	if !bytes.Contains(data, []byte("Silver Heron")) || bytes.Contains(data, []byte("Copper Finch")) {
		t.Fatal(string(data))
	}
	history, _ := json.Marshal(map[string]any{"record_id": receipt.RecordID})
	invoke(string(history), 0, "call", "memory_history", "--config", config, "--read-only")
	refused := invoke(`{}`, 2, "call", "memory_remember", "--config", config, "--read-only")
	if refused.Error.Code != "operation.read_only" {
		t.Fatal(refused)
	}
	invalid := invoke(`{"query":"PRIVATE-CANARY","query":"other"}`, 2, "call", "memory_recall", "--config", config)
	if invalid.Error.Code != "input.invalid" || strings.Contains(invalid.Error.Message, "PRIVATE-CANARY") {
		t.Fatal(invalid)
	}
	if !reflect.DeepEqual(before, treeDigest(t, filepath.Dir(database))) {
		t.Fatal("read-only CLI calls changed the signet")
	}
	for _, args := range [][]string{{"memory", "recall"}, {"signet", "bind"}, {"signet", "create-db"}, {"foundling", "list"}, {"migration", "preflight"}, {"export", "preview"}} {
		if out := invoke("", 2, args...); out.Error.Code != "operation.unknown" {
			t.Fatal(args, out)
		}
	}

	serveCompiled(ctx, t, binary, base)
	t.Log("Compiled CLI and server: signet create, call writes, correction/history, read-only file hashes, malformed input, removed commands, serve, a call beside the server, backup, status, clean stop and restore passed")
}

// serveCompiled creates a signet.db with the compiled CLI and serves it on
// loopback with a backup to a directory: MCP reads and writes over
// Streamable HTTP, status reports the shipped backup, an interrupt stops
// the server cleanly, and the CLI restores the write from the backup.
func serveCompiled(ctx context.Context, t *testing.T, binary, base string) {
	t.Helper()
	run := func(env []string, args ...string) api.Envelope {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = append(os.Environ(), env...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil || stderr.Len() != 0 {
			t.Fatalf("%v: %v %s %s", args, err, stdout.String(), stderr.String())
		}
		var out api.Envelope
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || !out.OK {
			t.Fatalf("%v: %v %s", args, err, stdout.String())
		}
		return out
	}
	database := filepath.Join(base, "served", "signet.db")
	if err := os.MkdirAll(filepath.Dir(database), 0700); err != nil {
		t.Fatal(err)
	}
	created := run(nil, "signet", "create", "--to", database, "--name", "Example", "--device-label", "Example server")
	signetID := created.Result.(map[string]any)["signet_id"].(string)

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"COMPILED_BACKUP_IDENTITY=" + id.String(), "COMPILED_BACKUP_SIGNING=" + base64.StdEncoding.EncodeToString(priv.Seed())}
	dest := filepath.Join(base, "backup-destination")
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	config := filepath.Join(base, "server.json")
	raw, _ := json.Marshal(map[string]any{"listen": address, "public_url": "http://" + address, "state_dir": filepath.Join(base, "state"), "owner": map[string]string{"name": "Example"}, "auth": "loopback-trust", "local_scope": "read-write",
		"signets": []map[string]string{{"slug": "primary", "database": database, "signet_id": signetID}},
		"backup": map[string]any{"spool_dir": filepath.Join(base, "spool"), "recipients": []string{id.Recipient().String()}, "verification_keys": []string{base64.StdEncoding.EncodeToString(pub)},
			"identity_env": "COMPILED_BACKUP_IDENTITY", "signing_key_env": "COMPILED_BACKUP_SIGNING", "destinations": []map[string]string{{"name": "local", "kind": "directory", "path": dest}}}})
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	// The server starts as launchd starts it: through a secrets wrapper that
	// reads the secrets (here from private files standing in for a secret
	// store) and execs its arguments, with none in its own environment.
	secrets := filepath.Join(base, "secrets")
	if err := os.Mkdir(secrets, 0700); err != nil {
		t.Fatal(err)
	}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if err := os.WriteFile(filepath.Join(secrets, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wrapper := filepath.Join(base, "with-secrets")
	script := "#!/bin/sh\nset -e\nexport COMPILED_BACKUP_IDENTITY=\"$(cat '" + secrets + "/COMPILED_BACKUP_IDENTITY')\"\n" +
		"export COMPILED_BACKUP_SIGNING=\"$(cat '" + secrets + "/COMPILED_BACKUP_SIGNING')\"\nexec \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var stdout, logs bytes.Buffer
	start := func() (stop func()) {
		t.Helper()
		serve := exec.CommandContext(ctx, wrapper, binary, "serve", "--config", config)
		serve.Stdout, serve.Stderr = &stdout, &logs
		if err := serve.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = serve.Process.Kill() })
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if r, err := http.Get("http://" + address + "/healthz"); err == nil {
				r.Body.Close()
				if r.StatusCode == http.StatusOK {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("server did not become healthy: %s", logs.String())
			}
		}
		return func() {
			t.Helper()
			if err := serve.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			if err := serve.Wait(); err != nil || stdout.Len() != 0 {
				t.Fatalf("server stop: %v %s %s", err, stdout.String(), logs.String())
			}
		}
	}
	stop := start()
	session, err := sdk.NewClient(&sdk.Implementation{Name: "compiled-test", Version: "1"}, nil).Connect(ctx, &sdk.StreamableClientTransport{Endpoint: "http://" + address + "/mcp", MaxRetries: -1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "memory_save", Arguments: json.RawMessage(`{"request_id":"compiled-request-0001","record":{"kind":"fact","summary":"Compiled route","body":"Golden Trail","basis":"user-direction","reason":"Synthetic compiled test"}}`)})
	if text, _ := json.Marshal(result.StructuredContent); err != nil || result.IsError || !bytes.Contains(text, []byte(`"durable":true`)) || !bytes.Contains(text, []byte(`"backup":"pending"`)) {
		t.Fatalf("server write: %v %s", err, text)
	}
	result, err = session.CallTool(ctx, &sdk.CallToolParams{Name: "search", Arguments: map[string]any{"query": "compiled route"}})
	if text, _ := json.Marshal(result.StructuredContent); err != nil || result.IsError || !bytes.Contains(text, []byte("Golden Trail")) {
		t.Fatalf("server search: %v %s", err, text)
	}
	// The CLI writes beside the running server, which reads it back.
	beside := exec.CommandContext(ctx, binary, "call", "memory_remember", "--config", config)
	beside.Stdin = strings.NewReader(`{"kind":"fact","summary":"Written beside the server","body":"Amber Lantern","basis":"user-direction","reason":"Synthetic compiled test"}`)
	if output, err := beside.CombinedOutput(); err != nil || !bytes.Contains(output, []byte(`"ok":true`)) {
		t.Fatalf("call beside the server: %v %s", err, output)
	}
	result, err = session.CallTool(ctx, &sdk.CallToolParams{Name: "search", Arguments: map[string]any{"query": "amber lantern"}})
	if text, _ := json.Marshal(result.StructuredContent); err != nil || result.IsError || !bytes.Contains(text, []byte("Amber Lantern")) {
		t.Fatalf("the server didn't see the CLI's write: %v %s", err, text)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		status, _ := json.Marshal(run(nil, "server", "status", "--config", config).Result)
		var streams []struct {
			Slug     string `json:"slug"`
			SignetID string `json:"signet_id"`
			Backup   []struct {
				State string `json:"state"`
			} `json:"backup"`
		}
		_ = json.Unmarshal(status, &streams)
		if len(streams) == 2 && streams[0].Slug == "primary" && streams[0].SignetID == signetID && len(streams[0].Backup) == 1 && streams[0].Backup[0].State == "shipped" &&
			streams[1].Slug == "server" && len(streams[1].Backup) == 1 && streams[1].Backup[0].State == "shipped" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("backup did not ship: %s %s", status, logs.String())
		}
	}
	stop()
	restoredDir := filepath.Join(base, "restored")
	restored := run(env, "backup", "restore", "--config", config, "--stream", "primary", "--to", restoredDir)
	path := restored.Result.(map[string]any)["path"].(string)
	run(nil, "signet", "check", path)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM revisions WHERE body = 'Golden Trail'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("restored signet holds %d copies of the write: %v", n, err)
	}

	// server.db deleted, its -wal and -shm left behind: the server's stream
	// restored by docs/server.md's steps brings its clients back (#501). The
	// leftover WAL deletes them, so using it with the restored file shows.
	serverDB := filepath.Join(base, "state", "server.db")
	clients := clientDevices(t, serverDB)
	if len(clients) == 0 {
		t.Fatal("server.db records no client")
	}
	leaveOnlyAWALDeletingClients(t, serverDB)
	restored = run(env, "backup", "restore", "--config", config, "--stream", "server", "--to", restoredDir)
	aside := t.TempDir()
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Rename(serverDB+suffix, filepath.Join(aside, "server.db"+suffix)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(restored.Result.(map[string]any)["path"].(string), serverDB); err != nil {
		t.Fatal(err)
	}
	start()()
	if got := clientDevices(t, serverDB); !reflect.DeepEqual(got, clients) {
		t.Fatalf("the restored server.db holds clients %v, want %v", got, clients)
	}
}

// clientDevices is a stopped server's client devices.
func clientDevices(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT device_key FROM client_devices ORDER BY device_key")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

// leaveOnlyAWALDeletingClients removes the database, leaving the -wal and
// -shm of a write that deleted its clients.
func leaveOnlyAWALDeletingClients(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("DELETE FROM client_devices"); err != nil {
		t.Fatal(err)
	}
	left := map[string][]byte{}
	for _, suffix := range []string{"-wal", "-shm"} {
		if left[suffix], err = os.ReadFile(path + suffix); err != nil || len(left[suffix]) == 0 {
			t.Fatalf("%s: %d bytes, %v", suffix, len(left[suffix]), err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for suffix, raw := range left {
		if err := os.WriteFile(path+suffix, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// treeDigest hashes a folder's files. As in dirState, a -shm and an empty
// -wal, which any read-only reader leaves (#514), don't count.
func treeDigest(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	result := make(map[string][32]byte)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, "-shm") || strings.HasSuffix(path, "-wal") && len(data) == 0 {
			return nil
		}
		result[path] = sha256.Sum256(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
