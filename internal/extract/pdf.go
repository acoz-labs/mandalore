package extract

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"time"

	pdfiumerrors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// PDF text comes from PDFium, compiled to WebAssembly (go-pdfium) and run
// by wazero inside the extraction child. The module is vendored beside
// this file and pinned by hash (bin/vendor-pdfium), so nothing is fetched
// at build or run time. It gets no filesystem, no network and at most
// pdfMemoryPages of linear memory, so a hostile PDF that makes PDFium
// allocate without end traps instead of growing.
const (
	pdfMemoryPages = 4096 // 64 KiB pages: 256 MiB
	// MaxPages is the most pages a PDF may have. A PDF with more, or with
	// more than MaxText of text, fails with ErrPDFLimit: no partial text
	// is ever returned for a PDF (the requester's condition on PDFium).
	MaxPages = 5000
	// pdfiumSHA256 pins pdfium/pdfium.wasm; bin/ci checks the file too.
	pdfiumSHA256 = "9113dda8d1a981133d2042837fe4692420ab362c1aa633a9a09c76c9b3f6820a"
)

//go:embed pdfium/pdfium.wasm
var pdfiumModule []byte

var (
	// ErrEncrypted is a PDF that needs a password.
	ErrEncrypted = errors.New("extract: the PDF is encrypted")
	// ErrPDFLimit is a PDF over MaxPages or MaxText.
	ErrPDFLimit = errors.New("extract: the PDF is over the page or text limit")
	// errModule is a vendored module that doesn't match its pin.
	errModule = errors.New("extract: the vendored PDFium module doesn't match its pinned sha256")
)

func moduleVerified() bool {
	sum := sha256.Sum256(pdfiumModule)
	return hex.EncodeToString(sum[:]) == pdfiumSHA256
}

// pdfRuntimeConfig is wazero's configuration for PDFium.
func pdfRuntimeConfig(cacheDir string) (wazero.RuntimeConfig, error) {
	rc := wazero.NewRuntimeConfig().
		WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
		WithMemoryLimitPages(pdfMemoryPages).
		// Close on context done keeps a guest that never returns from
		// blocking the child's garbage collector, so its CPU and memory
		// bounds still act (TestPDFRuntimeStopsALoopingGuest).
		WithCloseOnContextDone(true)
	if cacheDir == "" {
		return rc, nil
	}
	cache, err := wazero.NewCompilationCacheWithDir(cacheDir)
	if err != nil {
		return nil, err
	}
	return rc.WithCompilationCache(cache), nil
}

func pdfText(data []byte, cacheDir string) (Text, error) {
	if !moduleVerified() {
		return Text{}, errModule
	}
	rc, err := pdfRuntimeConfig(cacheDir)
	if err != nil {
		return Text{}, err
	}
	pool, err := webassembly.InitWithWASM(webassembly.Config{
		Context: context.Background(), MinIdle: 1, MaxIdle: 1, MaxTotal: 1, WASM: pdfiumModule,
		FSConfig: wazero.NewFSConfig(), RuntimeConfig: rc, Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		return Text{}, err
	}
	defer pool.Close()
	inst, err := pool.GetInstance(time.Minute)
	if err != nil {
		return Text{}, err
	}
	defer inst.Close()
	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &data})
	if errors.Is(err, pdfiumerrors.ErrPassword) || errors.Is(err, pdfiumerrors.ErrSecurity) {
		return Text{}, ErrEncrypted
	}
	if err != nil {
		return Text{}, err
	}
	count, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return Text{}, err
	}
	if count.PageCount > MaxPages {
		return Text{}, ErrPDFLimit
	}
	var w builder
	for i := 0; i < count.PageCount; i++ {
		w.page()
		page, err := inst.GetPageText(&requests.GetPageText{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}}})
		if err != nil {
			return Text{}, err
		}
		for _, line := range strings.FieldsFunc(page.Text, func(r rune) bool { return r == '\n' || r == '\r' }) {
			w.line(line)
		}
		if w.full {
			return Text{}, ErrPDFLimit
		}
	}
	if count.PageCount == 0 {
		w.page()
	}
	return w.result(), nil
}
