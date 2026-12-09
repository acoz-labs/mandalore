package render_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"github.com/acoz-labs/mandalore/internal/holotable/render"
)

type noLinks struct{}

func (noLinks) Link(string) (string, bool) { return "", false }

// An agent's text saved without fontFamily is stored with the hand-drawn
// font, and puck_render draws it exactly as a human's text saved with that
// font (#425; the requester's ruling A keeps puck_render's single font).
func TestAgentTextRendersAsHumanText(t *testing.T) {
	const rest = `"id":"t1","type":"text","x":10,"y":20,"width":120,"height":25,"text":"hello board","fontSize":20,"textAlign":"left","verticalAlign":"top"`
	checked := func(raw string) []byte {
		t.Helper()
		e, err := board.Check([]byte(raw), noLinks{})
		if err != nil {
			t.Fatal(err)
		}
		return e.JSON
	}
	agent := checked(`{` + rest + `}`)
	human := checked(`{` + rest + `,"fontFamily":5}`)
	if !bytes.Equal(agent, human) {
		t.Fatalf("stored differently:\nagent %s\nhuman %s", agent, human)
	}
	for _, f := range []func(context.Context, render.Scene, int) (render.Result, error){render.SVG, render.PNG} {
		a, err := f(context.Background(), render.Scene{Elements: [][]byte{agent}}, 0)
		if err != nil {
			t.Fatal(err)
		}
		h, err := f(context.Background(), render.Scene{Elements: [][]byte{human}}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a.Data, h.Data) || len(a.Data) == 0 {
			t.Fatalf("agent and human text render differently (%d and %d bytes)", len(a.Data), len(h.Data))
		}
	}
}
