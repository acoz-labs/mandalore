# PDFium, compiled to WebAssembly

`pdfium.wasm` is PDFium (https://pdfium.googlesource.com/pdfium) as built
to WebAssembly by go-pdfium (https://github.com/klippa-app/go-pdfium,
MIT), copied unchanged from the go-pdfium version `go.mod` pins by
`bin/vendor-pdfium`. PDFium's licence is BSD-3-Clause and Apache-2.0; see
`NOTICE`. `SHA256SUMS` pins it: `bin/ci` checks the file, and the
extraction child refuses a module whose hash differs from the one compiled
into `internal/extract/pdf.go`.
