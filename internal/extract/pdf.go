package extract

import (
	"context"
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
// by wazero inside the extraction child. The module gets no filesystem,
// no network and at most pdfMemoryPages of linear memory, so a hostile PDF
// that makes PDFium allocate without end traps instead of growing.
const (
	pdfMemoryPages = 4096 // 64 KiB pages: 256 MiB
	// MaxPages is the most pages read; later pages are left out and the
	// text marked truncated.
	MaxPages = 5000
)

// ErrEncrypted is a PDF that needs a password.
var ErrEncrypted = errors.New("extract: the PDF is encrypted")

func pdfText(data []byte, cacheDir string) (Text, error) {
	rc := wazero.NewRuntimeConfig().
		WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
		WithMemoryLimitPages(pdfMemoryPages).
		WithCloseOnContextDone(true)
	if cacheDir != "" {
		cache, err := wazero.NewCompilationCacheWithDir(cacheDir)
		if err != nil {
			return Text{}, err
		}
		rc = rc.WithCompilationCache(cache)
	}
	pool, err := webassembly.Init(webassembly.Config{
		Context: context.Background(), MinIdle: 1, MaxIdle: 1, MaxTotal: 1,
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
	var w builder
	for i := 0; i < count.PageCount && !w.full; i++ {
		if i == MaxPages {
			w.full = true
			break
		}
		w.page()
		page, err := inst.GetPageText(&requests.GetPageText{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}}})
		if err != nil {
			return Text{}, err
		}
		for _, line := range strings.FieldsFunc(page.Text, func(r rune) bool { return r == '\n' || r == '\r' }) {
			w.line(line)
		}
	}
	if count.PageCount == 0 {
		w.page()
	}
	return w.result(), nil
}
