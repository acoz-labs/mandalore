#!/bin/sh
# Prints this directory's HTML sources to the synthetic PDFs one level up,
# with Chrome's headless print (no header or footer, so no path or date
# lands on the page). Fonts are the repository's vendored OFL fonts.
# Run from this directory; CHROME defaults to the macOS install.
set -eu
CHROME=${CHROME:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
for name in chrome-article chrome-columns chrome-hebrew chrome-tables; do
  "$CHROME" --headless --disable-gpu --no-pdf-header-footer --allow-file-access-from-files \
    --print-to-pdf="../../pdf-$name.pdf" "file://$PWD/$name.html" 2>/dev/null
done
