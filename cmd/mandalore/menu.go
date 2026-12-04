package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/console"
)

// This adapter owns conversation flow only. Every durable operation delegates
// to the same API that non-interactive callers use.
type menu struct {
	ctx           context.Context
	in            *bufio.Reader
	out           io.Writer
	tui           *console.Console
	failed        bool
	outputErr     error
	releasePrefix string
	// Private test seams; never user-configurable scripts or operation names.
	releaseInvoke func(string, any) api.Envelope
}

var errMenuInputLimit = errors.New("answer exceeds 4096 bytes; menu stopped without interpreting remaining input")

func runMenu(ctx context.Context, args []string, input io.Reader, out io.Writer) int {
	f := flag.NewFlagSet("menu", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	plain := f.Bool("plain", false, "Numbered plain-text prompts")
	m := &menu{ctx: ctx, in: bufio.NewReader(input), out: out}
	f.StringVar(&m.releasePrefix, "prefix", "", "CLI installation prefix for the release journey")
	if err := f.Parse(args); err != nil || f.NArg() != 0 {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(out, help)
			return 0
		}
		return bad(out, "Invalid menu options; use --help.")
	}
	if !*plain {
		m.tui = console.New(input, out)
		if m.tui != nil {
			m.tui = m.tui.WithCancellation(ctx)
		}
	}
	m.block(console.Block{Title: "Mandalore", Body: "Memory across time and space. Opening this menu changes nothing. 3.0 signets are managed by the server and its commands; this menu installs the CLI."})
	choices := []string{"CLI · Install, update or select a retained runtime", "Exit"}
	for {
		if m.outputErr != nil {
			return 1
		}
		n, err := m.selectItem("What would you like to do?", choices, len(choices)-1)
		if err == nil && n == len(choices)-1 {
			break
		}
		if err == nil {
			err = m.chooseRelease()
		}
		if m.ctx.Err() != nil {
			return 130
		}
		if m.outputErr != nil {
			return 1
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, console.ErrBack) {
			continue
		}
		if err != nil {
			m.failed = true
			m.block(console.Block{Title: "[FAIL] Needs attention", Body: err.Error(), Tone: console.Failure})
			if errors.Is(err, errMenuInputLimit) {
				return 1
			}
		}
	}
	if m.ctx.Err() != nil {
		return 130
	}
	if m.failed {
		return 1
	}
	return 0
}

func (m *menu) block(b console.Block) {
	if m.outputErr != nil {
		return
	}
	if m.tui != nil {
		m.outputErr = m.tui.Block(b)
		return
	}
	_, m.outputErr = io.WriteString(m.out, console.RenderBlock(b, console.Theme{}, console.ReportWidth(m.out)))
}

func (m *menu) promptMark() {
	if m.outputErr == nil {
		_, m.outputErr = io.WriteString(m.out, "> ")
	}
}

// Require a complete newline-terminated answer. In particular, EOF after "2"
// is not approval. Keep one reader across every journey so buffered input is
// neither lost nor unexpectedly consumed by a second scanner.
func (m *menu) line() (string, error) {
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	if m.outputErr != nil {
		return "", m.outputErr
	}
	// A terminal's in-flight read may not return when stdin is closed. Let the
	// menu stop on cancellation without interpreting a partial/default answer.
	// There is at most one outstanding read: cancellation ends this invocation,
	// and the buffered result lets a later reader completion exit independently.
	type lineResult struct {
		raw []byte
		err error
	}
	result := make(chan lineResult, 1)
	go func() {
		raw, err := m.in.ReadSlice('\n')
		result <- lineResult{raw, err}
	}()
	var raw []byte
	var err error
	select {
	case <-m.ctx.Done():
		return "", m.ctx.Err()
	case value := <-result:
		raw, err = value.raw, value.err
	}
	if errors.Is(err, bufio.ErrBufferFull) {
		return "", errMenuInputLimit
	}
	if err != nil {
		return "", err
	}
	line := string(raw)
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	for _, r := range line {
		if unicode.IsControl(r) {
			return "", errors.New("answer contains terminal controls; enter plain text")
		}
	}
	line = strings.TrimSpace(line)
	if line == ":back" {
		return "", console.ErrBack
	}
	return line, nil
}

func (m *menu) selectItem(title string, choices []string, def int) (int, error) {
	if err := m.ctx.Err(); err != nil {
		return 0, err
	}
	if m.tui != nil {
		return m.tui.Select(title, choices, def)
	}
	for {
		m.block(console.Block{Title: title, Choices: choices, Body: fmt.Sprintf("Enter a number (default %d); :back cancels; EOF exits.", def+1)})
		m.promptMark()
		line, err := m.line()
		if err != nil {
			return 0, err
		}
		if line == "" {
			return def, nil
		}
		n, err := strconv.Atoi(line)
		if err == nil && n > 0 && n <= len(choices) {
			return n - 1, nil
		}
		m.block(console.Block{Title: "[WARN] Choose a listed number", Tone: console.Warning})
	}
}

func (m *menu) input(title, def string) (string, error) {
	if err := m.ctx.Err(); err != nil {
		return "", err
	}
	if m.tui != nil {
		value, err := m.tui.Input(title, def)
		if value == ":back" && err == nil {
			err = console.ErrBack
		}
		return value, err
	}
	m.block(console.Block{Title: title, Fields: []console.Field{{Label: "Default", Value: def}}, Body: ":back cancels; EOF exits."})
	m.promptMark()
	value, err := m.line()
	if err == nil && value == "" {
		value = def
	}
	return value, err
}

func (m *menu) confirm() error {
	if m.outputErr != nil {
		return m.outputErr
	}
	n, err := m.selectItem("Apply these changes?", []string{"No · Return without applying", "Yes · Apply this reviewed plan"}, 0)
	if err != nil {
		return err
	}
	if n == 0 {
		return console.ErrBack
	}
	return m.ctx.Err()
}

func (m *menu) call(name string, value any) api.Envelope {
	if value == nil {
		value = struct{}{}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return api.Failure("input.invalid", "Cannot encode operation input.", false)
	}
	return api.New(nil, false).Call(m.ctx, name, raw)
}

func (m *menu) outcome(title string, v api.Envelope) error {
	if !v.OK {
		if v.Error.ReleaseResult != nil {
			m.releaseResult(*v.Error.ReleaseResult)
		}
		message := v.Error.Message
		if v.Error.WriteMayHaveOccurred {
			message += " Changes may have occurred; inspect the retained paths and receipt before retrying. No automatic rollback was performed."
		}
		return errors.New(message)
	}
	m.block(console.Block{Title: "[PASS] " + title, Tone: console.Success})
	return nil
}

func (m *menu) jsonBlock(title string, value any) {
	// Small status objects are flattened into labeled fields, never dumped as
	// an unbounded raw log. Complete machine-readable receipts remain on the CLI.
	raw, _ := json.Marshal(value)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	var notice string
	_ = json.Unmarshal(fields["notice"], &notice)
	delete(fields, "notice")
	var ordered []console.Field
	var nested []string
	// json.Marshal sorts keys, but maps do not: derive display order separately.
	for _, key := range sortedMenuKeys(fields) {
		var object map[string]json.RawMessage
		if json.Unmarshal(fields[key], &object) == nil && len(object) > 0 {
			nested = append(nested, key)
			continue
		}
		value := string(fields[key])
		var text string
		if json.Unmarshal(fields[key], &text) == nil {
			value = text
		}
		ordered = append(ordered, console.Field{Label: strings.ReplaceAll(key, "_", " "), Value: value})
	}
	m.block(console.Block{Title: title, Body: notice, Fields: ordered})
	for _, key := range nested {
		m.jsonBlock(title+" · "+strings.ReplaceAll(key, "_", " "), fields[key])
	}
}

func sortedMenuKeys(fields map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
