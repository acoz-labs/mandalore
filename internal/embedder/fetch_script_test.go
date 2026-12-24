package embedder

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// bin/fetch-embedder run with stub curl, shasum and tar first on PATH:
// nothing is downloaded. The stub curl writes "good" (or "bad" for a URL
// containing STUB_BAD) and logs its arguments; the stub shasum gives a
// "good" file its pinned hash, by name, and anything else zeros; the stub
// tar unpacks a llama-server.

func writeStub(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
}

type fetchRun struct {
	dest, log string
	env       []string
}

// newFetchRun makes the stubs and a destination outside any repository.
func newFetchRun(t *testing.T) *fetchRun {
	t.Helper()
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "darwin/arm64", "linux/amd64", "linux/arm64":
	default:
		t.Skip("bin/fetch-embedder pins no llama.cpp build for this platform")
	}
	stubs := t.TempDir()
	log := filepath.Join(stubs, "curl.log")
	shas := filepath.Join(stubs, "shas")
	var lines []string
	for name, sha := range map[string]string{
		"llama-b12909-bin-macos-arm64.tar.gz":  "13b33f7ce475c97b9030c3873a8d1d0bbbfee70544ea2d177395fb962edddd73",
		"llama-b12909-bin-ubuntu-x64.tar.gz":   "ccccd27421ff50287d7cccc4a6e333f519693cbe5077f2c6af333fc562b7457d",
		"llama-b12909-bin-ubuntu-arm64.tar.gz": "d09eb09dc77a9538ba1fb8b7dd6823242467dde17e03f857389b31a2d37dc730",
		"Qwen3-Embedding-0.6B-Q8_0.gguf":       Qwen3SHA256,
		"embeddinggemma-300M-Q8_0.gguf":        EmbeddingGemmaSHA256,
	} {
		lines = append(lines, name+" "+sha)
	}
	os.WriteFile(shas, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	writeStub(t, stubs, "curl", `out= url=
echo "$*" >> "$STUB_LOG"
while [ $# -gt 0 ]; do
  case $1 in -o) out=$2; shift ;; -*) ;; *) url=$1 ;; esac
  shift
done
case $url in *"$STUB_BAD"*) [ -n "$STUB_BAD" ] && { echo bad > "$out"; exit 0; } ;; esac
echo good > "$out"
`)
	writeStub(t, stubs, "shasum", `file=$3
name=$(basename "$file" .part)
if [ "$(cat "$file")" = good ]; then
  sha=$(grep "^$name " "$STUB_SHAS" | cut -d' ' -f2)
else
  sha=0000000000000000000000000000000000000000000000000000000000000000
fi
echo "$sha  $file"
`)
	writeStub(t, stubs, "tar", `while [ $# -gt 0 ]; do
  case $1 in -C) dir=$2; shift ;; esac
  shift
done
mkdir -p "$dir/build/bin"
printf '#!/bin/sh\n' > "$dir/build/bin/llama-server"
chmod 700 "$dir/build/bin/llama-server"
`)
	return &fetchRun{
		dest: filepath.Join(t.TempDir(), "embedder"),
		log:  log,
		env:  append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"), "STUB_LOG="+log, "STUB_SHAS="+shas),
	}
}

func (f *fetchRun) run(t *testing.T, extra []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(filepath.Join("..", "..", "bin", "fetch-embedder"), append(args, f.dest)...)
	cmd.Env = append(f.env, extra...)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		return errb.String(), err
	}
	return out.String(), nil
}

func (f *fetchRun) curls() []string {
	raw, _ := os.ReadFile(f.log)
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// The printed embedder object names the fetched model and its pinned hash:
// embeddinggemma's with --model embeddinggemma, from its pinned revision,
// and Qwen3's with no --model (plan B41).
func TestFetchPrintsTheEmbedder(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		file, sha  string
		repository string
	}{
		{nil, "Qwen3-Embedding-0.6B-Q8_0.gguf", Qwen3SHA256, "Qwen/Qwen3-Embedding-0.6B-GGUF/resolve/370f27d7550e0def9b39c1f16d3fbaa13aa67728/"},
		{[]string{"--model", "qwen3"}, "Qwen3-Embedding-0.6B-Q8_0.gguf", Qwen3SHA256, "Qwen/Qwen3-Embedding-0.6B-GGUF/resolve/370f27d7550e0def9b39c1f16d3fbaa13aa67728/"},
		{[]string{"--model", "embeddinggemma"}, "embeddinggemma-300M-Q8_0.gguf", EmbeddingGemmaSHA256, "ggml-org/embeddinggemma-300M-GGUF/resolve/0f741b5a6585bd53aeb15cd1372c56f2a0f65e12/"},
	} {
		f := newFetchRun(t)
		out, err := f.run(t, nil, tc.args...)
		if err != nil {
			t.Fatalf("%v: %v: %s", tc.args, err, out)
		}
		var got struct {
			Embedder Config `json:"embedder"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%v: %v: %s", tc.args, err, out)
		}
		e := got.Embedder
		if filepath.Base(e.Model) != tc.file || e.ModelSHA256 != tc.sha || filepath.Base(e.Binary) != "llama-server" {
			t.Errorf("%v: printed %+v", tc.args, e)
		}
		if curls := f.curls(); len(curls) != 2 || !strings.Contains(curls[1], "https://huggingface.co/"+tc.repository+tc.file) {
			t.Errorf("%v: fetched %q", tc.args, curls)
		}
	}
	f := newFetchRun(t)
	if _, err := f.run(t, nil, "--model", "other"); err == nil {
		t.Error("an unknown model was fetched")
	}
}

// A file whose hash isn't the pinned one is refused and removed (B39).
func TestFetchRefusesWrongHash(t *testing.T) {
	f := newFetchRun(t)
	out, err := f.run(t, []string{"STUB_BAD=embeddinggemma-300M"}, "--model", "embeddinggemma")
	if err == nil || !strings.Contains(out, "not the pinned "+EmbeddingGemmaSHA256) {
		t.Fatalf("not refused: %v: %s", err, out)
	}
	for _, name := range []string{"embeddinggemma-300M-Q8_0.gguf", "embeddinggemma-300M-Q8_0.gguf.part"} {
		if _, err := os.Stat(filepath.Join(f.dest, name)); err == nil {
			t.Errorf("%s left behind", name)
		}
	}
}

// Every download is HTTPS only, TLS 1.2 or later (B40).
func TestFetchUsesHTTPSOnly(t *testing.T) {
	f := newFetchRun(t)
	if out, err := f.run(t, nil, "--model", "embeddinggemma"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, c := range f.curls() {
		if !strings.Contains(c, "--proto =https --tlsv1.2") {
			t.Errorf("curl %s", c)
		}
	}
}

// A destination inside a Git repository is refused: the model stays out of
// every repository (B42).
func TestFetchRefusesARepository(t *testing.T) {
	f := newFetchRun(t)
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	f.dest = filepath.Join(repo, "models", "embedder")
	if out, err := f.run(t, nil, "--model", "embeddinggemma"); err == nil || !strings.Contains(out, "inside a Git repository") {
		t.Fatalf("not refused: %v: %s", err, out)
	}
	if len(f.curls()) != 0 {
		t.Fatal("downloaded into a repository")
	}
	if _, err := os.Stat(filepath.Join(repo, "models")); err == nil {
		t.Fatal("created a directory inside the repository before refusing")
	}
}

// A second run with the files in place downloads nothing.
func TestFetchIsIdempotent(t *testing.T) {
	f := newFetchRun(t)
	if out, err := f.run(t, nil, "--model", "embeddinggemma"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	n := len(f.curls())
	if out, err := f.run(t, nil, "--model", "embeddinggemma"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if again := len(f.curls()); again != n {
		t.Fatalf("the second run called curl %d times", again-n)
	}
}
