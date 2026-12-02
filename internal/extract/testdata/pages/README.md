# Synthetic page set

Pages written for the extractor's candidate test; no real content. Each
`<name>.<html|pdf>` has `<name>.want.md`, its expected text in the
extractor's format (headings as `#` lines where the source marks them,
pages separated by a form feed). `pages.json` gives a media type where it
isn't the extension's default (the Cyrillic page declares its charset only
in the HTTP header).

- HTML: hand-written, with the boilerplate real sites carry (navigation,
  cookie banners, comments, related links, footers), including legacy
  charsets (windows-1252, Shift_JIS) and right-to-left text.
- `pdf-chrome-*`: printed from `gen/print/*.html` by Chrome's headless
  print (`gen/print/print.sh`), with the repository's vendored OFL fonts.
- `pdf-go-*` and `pdf-hand.pdf`: written by `gen/` (`go run .` there), a
  separate module so its PDF writer never enters the server's `go.mod`.
  `pdf-hand.pdf` is built by hand: kerned `TJ` arrays, a hex string, an
  octal escape and an incremental update adding a second page.
