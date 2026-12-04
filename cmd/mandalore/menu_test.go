package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

func menuTrial(t *testing.T, script string, args ...string) (string, int) {
	t.Helper()
	var out bytes.Buffer
	code := run(context.Background(), append([]string{"menu", "--plain"}, args...), strings.NewReader(script), &out, &out)
	return out.String(), code
}

func TestMenuExitAndIncompleteInputDoNotConsent(t *testing.T) {
	for _, script := range []string{"", "2\n", ":back\n", "garbage\n2\n"} {
		out, code := menuTrial(t, script)
		if code != 0 || !strings.Contains(out, "Opening this menu changes nothing") || strings.Contains(out, "\x1b") {
			t.Fatal(code, out)
		}
	}
}

func TestMenuCancelledContextCannotApply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	if code := run(ctx, []string{"menu", "--plain"}, strings.NewReader("1\n"), &out, &out); code != 130 {
		t.Fatal(code, out.String())
	}
}

type failedMenuWriter struct{}

func (failedMenuWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestMenuOverlongInputStopsWithoutReadingFollowingConsent(t *testing.T) {
	out, code := menuTrial(t, strings.Repeat("x", 8192)+"\n2\n")
	if code != 1 || !strings.Contains(out, "answer exceeds") {
		t.Fatal(code, out)
	}
}

func TestMenuNestedStatusUsesReadableFieldsNotRawJSON(t *testing.T) {
	var out bytes.Buffer
	m := &menu{out: &out}
	m.jsonBlock("Status", map[string]any{"notice": "A readable status explanation.", "last_attempt": map[string]any{"state": "pending", "delivered": false}})
	text := out.String()
	if !strings.Contains(text, "Status · last attempt") || !strings.Contains(text, "pending") || strings.Contains(text, "{\"") || strings.Contains(text, "notice:") {
		t.Fatal(text)
	}
}
