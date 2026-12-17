package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"github.com/acoz-labs/mandalore/internal/holotable/render"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// Renders (docs/design/3.0/07-pucks-and-holotable.md, "Render"): a puck's
// board drawn by internal/holotable/render, for agents through puck_render
// and for the owner at /p/<puck>/render.(svg|png).

// renderSlots lets one render run at a time across the server: a render
// holds its image in memory (up to 4,096 pixels a side) and decodes board
// images, so renders queue rather than add up.
var renderSlots = make(chan struct{}, 1)

const (
	defaultRenderSide = 1600
	minRenderSide     = 64
	// maxRenderImageBytes bounds the PNG a tool result carries; a larger
	// one is drawn again smaller.
	maxRenderImageBytes = 4 << 20
)

// boardScene reads what a render draws, under the signet's lock: the
// board's live elements, or a frame's only, and their images' bytes.
func (s *signet) boardScene(puckID, blockID, frame string) (memory.BoardRead, render.Scene, error) {
	block, err := s.memory.BoardOfPuck(puckID, blockID)
	if err != nil {
		return memory.BoardRead{}, render.Scene{}, err
	}
	read, err := s.memory.ReadBoard(block)
	if err != nil {
		return read, render.Scene{}, err
	}
	if frame != "" {
		raws := make([]json.RawMessage, len(read.Elements))
		for i, e := range read.Elements {
			raws[i] = e.Element()
		}
		keep, found := board.FrameMembers(raws, frame)
		if !found {
			return read, render.Scene{}, fmt.Errorf("%w: no live frame on this board has that ID", memory.ErrInvalidInput)
		}
		members := read.Elements[:0:0]
		for i, e := range read.Elements {
			if keep[i] {
				members = append(members, e)
			}
		}
		read.Elements = members
	}
	scene := render.Scene{Files: map[string][]byte{}}
	used := map[string]bool{}
	for _, e := range read.Elements {
		scene.Elements = append(scene.Elements, []byte(e.JSON))
		used[e.FileID] = true
	}
	for id, hash := range read.Files {
		if frame != "" && !used[id] {
			continue
		}
		if data, err := s.memory.Blob(hash); err == nil {
			scene.Files[id] = data
		}
	}
	return read, scene, nil
}

// renderDeadline bounds one render, its wait for the slot included; the
// renderer's work budget keeps a render well inside it.
const renderDeadline = 30 * time.Second

// draw renders a scene in one of the render slots. A cancelled call or a
// render past its deadline gives the slot up between elements.
func draw(ctx context.Context, scene render.Scene, format string, side int) (render.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, renderDeadline)
	defer cancel()
	select {
	case renderSlots <- struct{}{}:
	case <-ctx.Done():
		return render.Result{}, ctx.Err()
	}
	defer func() { <-renderSlots }()
	if format == "svg" {
		return render.SVG(ctx, scene, side)
	}
	return render.PNG(ctx, scene, side)
}

// PuckRenderInput is puck_render's input.
type PuckRenderInput struct {
	PuckID  string `json:"puck_id" jsonschema:"The puck (puck-…)."`
	BlockID string `json:"block_id,omitempty" jsonschema:"Which board block (blk-…); omitted, the puck's first board."`
	Frame   string `json:"frame,omitempty" jsonschema:"Draw only this frame: the frame, what it holds and their labels (the frame's element ID)."`
	Format  string `json:"format,omitempty" jsonschema:"png (the default; returned as an image) or svg (returned as text, if it fits a tool result)."`
	MaxSide int    `json:"max_side,omitempty" jsonschema:"The longer side in pixels: default 1600, range 64–4096."`
}

// RenderResult describes a render; a PNG comes beside it as an image.
type RenderResult struct {
	SignetID string `json:"signet_id"`
	PuckID   string `json:"puck_id"`
	BlockID  string `json:"block_id"`
	Frame    string `json:"frame,omitempty"`
	Seq      int64  `json:"seq"`
	Elements int    `json:"element_count"`
	Format   string `json:"format"`
	Bytes    int    `json:"bytes"`
	// Partial says a bound left part of the board undrawn; the render
	// says so too.
	Partial  bool   `json:"partial,omitempty"`
	Link     string `json:"link"`
	LinkNote string `json:"link_note,omitempty"`
	SVG      string `json:"svg,omitempty"`
}

var puckIDPattern = regexp.MustCompile(`^puck-[0-9a-hjkmnp-tv-z]{26}$`)
var blockIDPattern = regexp.MustCompile(`^blk-[0-9a-hjkmnp-tv-z]{26}$`)

// puckRender serves puck_render. It reads the board under the signet's
// lock and draws it outside it, so a render never holds up other calls.
func (s *signet) puckRender(ctx context.Context, raw []byte) *sdk.CallToolResult {
	var in PuckRenderInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return result(api.Failure("input.invalid", "Invalid puck_render input.", false))
	}
	if in.Format == "" {
		in.Format = "png"
	}
	if in.MaxSide == 0 {
		in.MaxSide = defaultRenderSide
	}
	switch {
	case !puckIDPattern.MatchString(in.PuckID):
		return result(api.Failure("input.invalid", "puck_id is a puck ID (puck-…).", false))
	case in.BlockID != "" && !blockIDPattern.MatchString(in.BlockID):
		return result(api.Failure("input.invalid", "block_id is a block ID (blk-…).", false))
	case len(in.Frame) > 64:
		return result(api.Failure("input.invalid", "frame is an element ID of at most 64 bytes.", false))
	case in.Format != "png" && in.Format != "svg":
		return result(api.Failure("input.invalid", "format is png or svg.", false))
	case in.MaxSide < minRenderSide || in.MaxSide > render.MaxSide:
		return result(api.Failure("input.invalid", fmt.Sprintf("max_side is %d–%d.", minRenderSide, render.MaxSide), false))
	}
	s.mu.Lock()
	read, scene, err := s.boardScene(in.PuckID, in.BlockID, in.Frame)
	s.mu.Unlock()
	if err != nil {
		if errors.Is(err, memory.ErrInvalidInput) {
			return result(api.Failure("input.invalid", err.Error(), false))
		}
		return result(api.Failure("store.unavailable", "Cannot read the board.", true))
	}
	out := RenderResult{SignetID: s.memory.ID(), PuckID: read.PuckID, BlockID: read.Block.BlockID, Frame: in.Frame, Seq: read.Seq, Elements: len(read.Elements), Format: in.Format, Link: s.puckLink(read.PuckID), LinkNote: s.server.linkNote()}
	if in.Format == "svg" {
		svg, err := draw(ctx, scene, "svg", in.MaxSide)
		if err != nil {
			return result(renderFailure(ctx))
		}
		out.SVG, out.Bytes, out.Partial = string(svg.Data), len(svg.Data), svg.Partial
		if !fitsJSON(api.Success(out), api.MaxOutputBytes) {
			return result(api.Failure("limit.exceeded", fmt.Sprintf("The SVG is %d bytes, more than a tool result holds; ask for png.", len(svg.Data)), false))
		}
		return result(api.Success(out))
	}
	// A PNG too large for a tool result is drawn again smaller, at most
	// twice.
	var png render.Result
	side := in.MaxSide
	for try := 0; ; try++ {
		png, err = draw(ctx, scene, "png", side)
		if err != nil {
			return result(renderFailure(ctx))
		}
		if len(png.Data) <= maxRenderImageBytes {
			break
		}
		if try == 2 || side*2/3 < minRenderSide {
			return result(api.Failure("limit.exceeded", "The board's PNG is too large for a tool result; ask for a smaller max_side.", false))
		}
		side = side * 2 / 3
	}
	out.Bytes, out.Partial = len(png.Data), png.Partial
	res := result(api.Success(out))
	res.Content = append(res.Content, &sdk.ImageContent{Data: png.Data, MIMEType: "image/png"})
	return res
}

// renderFailure is a render that didn't finish: the call was cancelled, or
// the render passed its deadline.
func renderFailure(ctx context.Context) api.Envelope {
	if ctx.Err() != nil {
		return api.Failure("operation.cancelled", "Cancelled before the render finished.", false)
	}
	return api.Failure("render.failed", "The board couldn't be drawn in time.", true)
}

// puckRenderPage serves /p/<puck>/render.(svg|png) to the owner: the
// puck's first board, or ?block=<blk-…>, or one frame of it, ?frame=<id>,
// at most ?max=<pixels> a side
// (4,096 when omitted). Renders are files: no script runs even when one
// is opened directly.
func (s *Server) puckRenderPage(w http.ResponseWriter, r *http.Request, session *ownerSession, id, format string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	block, frame := q.Get("block"), q.Get("frame")
	side := render.MaxSide
	if v := q.Get("max"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < minRenderSide || n > render.MaxSide {
			http.Error(w, fmt.Sprintf("max is %d–%d", minRenderSide, render.MaxSide), http.StatusBadRequest)
			return
		}
		side = n
	}
	if block != "" && !blockIDPattern.MatchString(block) {
		http.Error(w, "block is a block ID", http.StatusBadRequest)
		return
	}
	if len(frame) > 64 {
		http.Error(w, "frame is an element ID", http.StatusBadRequest)
		return
	}
	g, err := s.findPuck(id)
	switch {
	case errors.Is(err, errDuplicatePuck):
		http.Error(w, "this puck ID is in more than one signet this server serves", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	case g == nil:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	g.mu.Lock()
	_, scene, err := g.boardScene(id, block, frame)
	g.mu.Unlock()
	if err != nil {
		if errors.Is(err, memory.ErrInvalidInput) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	body, err := draw(r.Context(), scene, format, side)
	if err != nil {
		http.Error(w, "not drawn", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	if body.Partial {
		h.Set("X-Render-Partial", "true")
	}
	h.Set("Content-Security-Policy", filePolicy)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	if format == "svg" {
		h.Set("Content-Type", "image/svg+xml")
	} else {
		h.Set("Content-Type", "image/png")
	}
	_, _ = w.Write(body.Data)
}

// renderDescription is puck_render's tool description.
const renderDescription = "See a puck's board as the human left it, freehand marks included: a PNG (an image) or SVG (text) of the puck's first board, or block_id's. Shapes, arrows, text, strokes and images are drawn at their positions, not in Excalidraw's hand-drawn style. Read the elements themselves with get on the block."
