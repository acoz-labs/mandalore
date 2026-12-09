// Package board checks Excalidraw board elements before they are stored
// (docs/changes/312-pucks-holotable/plan.md, "Board elements and the
// renderer"). Agents and the owner's page both send elements; each is
// checked against an allowlist of types and keys taken from Excalidraw
// 0.18.1's element types, with bounds on every number, string and list,
// and written back as normalized JSON: unknown keys and customData are
// dropped, colours are put in a fixed form, links pass the link
// rule. A stored element is therefore something the page's Excalidraw and
// the Go renderer can draw, and nothing an agent invented.
package board

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
)

// Bounds.
const (
	// MaxElementBytes is one element's JSON: within what get returns over
	// MCP (a 64 KiB tool result), so an agent can read every element it
	// might otherwise leave out of its scene and delete.
	MaxElementBytes = 48 << 10
	MaxElements     = 10_000    // live elements per board (the store also allows 100,000 tombstones, counted apart: memory.MaxBoardTombstones)
	MaxBoardBytes   = 8 << 20   // stored element JSON per board
	MaxPoints       = 2_000     // per linear or freedraw element, within MaxElementBytes
	MaxTextBytes    = 64 << 10  // a text element's text
	MaxCoordinate   = 1_000_000 // |x|, |y| and point coordinates
	MaxSize         = 100_000   // |width|, |height|
	MaxListItems    = 256       // groupIds, boundElements, fixedSegments
)

var (
	// ErrInvalid is an element that isn't one; input.invalid.
	ErrInvalid = errors.New("invalid board element")
	// ErrTooLarge is an element over a bound; limit.exceeded.
	ErrTooLarge = errors.New("board element over a limit")
)

// Element is a checked element: its identity and versioning, the file it
// shows, and its normalized JSON.
type Element struct {
	ID        string
	Type      string
	Version   int64
	Nonce     int64
	IsDeleted bool
	FileID    string // image elements
	JSON      []byte
	// Normalized says the stored form differs from what was sent: a key
	// dropped, a colour or link rewritten. The page must then adopt the
	// stored form, so the merge stores it as a new version.
	Normalized bool
	// FontFilled says the element is a live text sent without fontFamily,
	// given DefaultFontFamily (#425): the merge then reads a stored text
	// without a font as that font, while an explicit one compares as sent.
	FontFilled bool
}

// DefaultFontFamily is the font a live text saved without one is given:
// Excalifont, the hand-drawn font the page draws human text in (#425).
const DefaultFontFamily = 5

// Linker checks a link URL (Links, the link rule).
type Linker interface {
	Link(string) (string, bool)
}

// kind is how one key's value is checked.
type kind int

const (
	kCoord      kind = iota // a finite number within ±MaxCoordinate
	kSize                   // a finite number within ±MaxSize
	kNumber                 // any finite number within ±MaxCoordinate
	kAngle                  // a finite number within ±2π·1000
	kUnit                   // a finite number in 0..1 (opacity is 0..100: kPercent)
	kPercent                // a finite number in 0..100
	kStrokeW                // a finite number in 0..1000
	kInt                    // an integer within ±2^53
	kBool                   // true or false
	kNullBool               // true, false or null
	kColor                  // a colour, replaced by the default when it isn't one
	kID                     // an element ID
	kNullID                 // an element ID or null
	kIDs                    // a list of element IDs
	kIndex                  // a fractional index string or null
	kEnum                   // one of a key's values
	kNullEnum               // one of a key's values, or null
	kText                   // a string up to MaxTextBytes
	kName                   // a string up to 256 bytes, or null
	kFileID                 // a file ID or null
	kLink                   // a link URL or null; one that fails the rule is null
	kRoundness              // null or {type, value?}
	kBound                  // null or a list of {id, type}
	kPoints                 // a list of [x, y]
	kPoint                  // [x, y] or null
	kPressures              // a list of numbers in 0..1
	kBinding                // null or {elementId, focus, gap, fixedPoint?}
	kSegments               // null or a list of {start, end, index}
	kScale                  // [x, y]
	kCrop                   // null or {x, y, width, height, naturalWidth, naturalHeight}
	kFontSize               // a finite number in 1..1000
	kFontFamily             // an integer in 1..20
	kLineHeight             // a finite number in 0.1..10
	kVersion                // an integer in 0..MaxVersion
)

// MaxVersion bounds versions and nonces well inside what JavaScript reads
// exactly, so a version the server bumps can't round back for the page.
const MaxVersion = 1<<31 - 1

// base are every element's keys; each type adds its own.
var base = map[string]kind{
	"id": kID, "type": kEnum, "x": kCoord, "y": kCoord, "width": kSize, "height": kSize, "angle": kAngle,
	"strokeColor": kColor, "backgroundColor": kColor, "fillStyle": kEnum, "strokeWidth": kStrokeW, "strokeStyle": kEnum,
	"roundness": kRoundness, "roughness": kStrokeW, "opacity": kPercent, "seed": kInt, "version": kVersion, "versionNonce": kVersion,
	"index": kIndex, "isDeleted": kBool, "groupIds": kIDs, "frameId": kNullID, "boundElements": kBound, "updated": kInt,
	"link": kLink, "locked": kBool,
}

var linear = map[string]kind{"points": kPoints, "lastCommittedPoint": kPoint, "startBinding": kBinding, "endBinding": kBinding,
	"startArrowhead": kNullEnum, "endArrowhead": kNullEnum}

// types are the element types a board may hold and each one's own keys.
// embeddable, iframe, magicframe and any later type are refused.
var types = map[string]map[string]kind{
	"rectangle": {},
	"diamond":   {},
	"ellipse":   {},
	"line":      merge(linear, map[string]kind{"polygon": kBool}),
	"arrow":     merge(linear, map[string]kind{"elbowed": kBool, "fixedSegments": kSegments, "startIsSpecial": kNullBool, "endIsSpecial": kNullBool}),
	"freedraw":  {"points": kPoints, "pressures": kPressures, "simulatePressure": kBool, "lastCommittedPoint": kPoint},
	"text": {"fontSize": kFontSize, "fontFamily": kFontFamily, "text": kText, "textAlign": kEnum, "verticalAlign": kEnum,
		"containerId": kNullID, "originalText": kText, "autoResize": kBool, "lineHeight": kLineHeight},
	"image": {"fileId": kFileID, "status": kEnum, "scale": kScale, "crop": kCrop},
	"frame": {"name": kName},
}

func merge(a, b map[string]kind) map[string]kind {
	out := map[string]kind{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// enums are the values an enum key may take.
var enums = map[string][]string{
	"type":           nil, // checked against types
	"fillStyle":      {"hachure", "cross-hatch", "solid", "zigzag"},
	"strokeStyle":    {"solid", "dashed", "dotted"},
	"textAlign":      {"left", "center", "right"},
	"verticalAlign":  {"top", "middle", "bottom"},
	"status":         {"pending", "saved", "error"},
	"startArrowhead": arrowheads,
	"endArrowhead":   arrowheads,
}

var arrowheads = []string{"arrow", "bar", "dot", "circle", "circle_outline", "triangle", "triangle_outline", "diamond",
	"diamond_outline", "crowfoot_one", "crowfoot_many", "crowfoot_one_or_many"}

var (
	idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// jsReserved are names of JavaScript object properties: an element or
	// group with one of these IDs would collide with them in the plain
	// objects Excalidraw keys selections by.
	jsReserved = map[string]bool{"__proto__": true, "constructor": true, "prototype": true, "hasOwnProperty": true,
		"isPrototypeOf": true, "propertyIsEnumerable": true, "toString": true, "toLocaleString": true, "valueOf": true,
		"__defineGetter__": true, "__defineSetter__": true, "__lookupGetter__": true, "__lookupSetter__": true}
	indexPattern  = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	fileIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	hexColor      = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
)

// namedColors are the CSS colour names Excalidraw's palette and agents use.
var namedColors = map[string]bool{"transparent": true, "black": true, "white": true, "red": true, "green": true, "blue": true,
	"yellow": true, "orange": true, "purple": true, "pink": true, "gray": true, "grey": true, "brown": true, "cyan": true, "magenta": true}

// Check checks one element. It refuses a non-object, a missing or bad ID, an
// unknown type, a value of the wrong kind (input.invalid) and any value over
// a bound (limit.exceeded); it drops unknown keys and customData, replaces a
// colour it doesn't know with the default and a link the rule refuses with
// null.
func Check(raw []byte, links Linker) (Element, error) {
	if len(raw) > MaxElementBytes {
		return Element{}, fmt.Errorf("%w: an element is %d bytes; the limit is %d", ErrTooLarge, len(raw), MaxElementBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var in map[string]any
	if err := dec.Decode(&in); err != nil || dec.More() {
		return Element{}, fmt.Errorf("%w: not a JSON object", ErrInvalid)
	}
	id, _ := in["id"].(string)
	if !idPattern.MatchString(id) || jsReserved[id] {
		return Element{}, fmt.Errorf("%w: id must be 1–64 letters, digits, - or _", ErrInvalid)
	}
	typ, _ := in["type"].(string)
	own, ok := types[typ]
	if !ok {
		return Element{}, fmt.Errorf("%w: element %s: type isn't one a board may hold", ErrInvalid, id)
	}
	out := map[string]any{}
	for key, v := range in {
		k, ok := base[key]
		if !ok {
			if k, ok = own[key]; !ok {
				continue // unknown keys, customData among them, are dropped
			}
		}
		if key == "type" {
			out[key] = typ
			continue
		}
		val, err := check(key, k, v, links)
		if err != nil {
			return Element{}, fmt.Errorf("element %s: %s: %w", id, key, err)
		}
		out[key] = val
	}
	e := Element{ID: id, Type: typ}
	if typ == "text" && out["isDeleted"] != true {
		if _, ok := out["fontFamily"]; !ok {
			out["fontFamily"] = int64(DefaultFontFamily)
			e.FontFilled = true
		}
	}
	for _, need := range []string{"x", "y"} {
		if _, ok := out[need]; !ok {
			return Element{}, fmt.Errorf("%w: element %s needs %s", ErrInvalid, id, need)
		}
	}
	if v, ok := out["version"].(int64); ok {
		e.Version = v
	}
	if v, ok := out["versionNonce"].(int64); ok {
		e.Nonce = v
	}
	e.IsDeleted, _ = out["isDeleted"].(bool)
	if f, ok := out["fileId"].(string); ok {
		e.FileID = f
	}
	var err error
	if e.JSON, err = json.Marshal(out); err != nil {
		return Element{}, fmt.Errorf("%w: can't encode", ErrInvalid)
	}
	var back map[string]any
	dec = json.NewDecoder(bytes.NewReader(e.JSON))
	dec.UseNumber()
	if dec.Decode(&back) != nil {
		return Element{}, fmt.Errorf("%w: can't encode", ErrInvalid)
	}
	e.Normalized = !sameValue(in, back)
	if len(e.JSON) > MaxElementBytes {
		return Element{}, fmt.Errorf("%w: an element is %d bytes; the limit is %d", ErrTooLarge, len(e.JSON), MaxElementBytes)
	}
	return e, nil
}

var (
	errKind  = errors.New("isn't the right kind of value")
	errBound = errors.New("is over its bound")
)

func wrap(err error) error {
	if errors.Is(err, errBound) {
		return fmt.Errorf("%w: %v", ErrTooLarge, err)
	}
	return fmt.Errorf("%w: %v", ErrInvalid, err)
}

func number(v any, lo, hi float64) (float64, error) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, errKind
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, errKind
	}
	if f < lo || f > hi {
		return 0, errBound
	}
	return f, nil
}

func point(v any) ([]float64, error) {
	list, ok := v.([]any)
	if !ok || len(list) != 2 {
		return nil, errKind
	}
	x, err := number(list[0], -MaxCoordinate, MaxCoordinate)
	if err != nil {
		return nil, err
	}
	y, err := number(list[1], -MaxCoordinate, MaxCoordinate)
	if err != nil {
		return nil, err
	}
	return []float64{x, y}, nil
}

func object(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func check(key string, k kind, v any, links Linker) (any, error) {
	val, err := checkKind(key, k, v, links)
	if err != nil {
		return nil, wrap(err)
	}
	return val, nil
}

func checkKind(key string, k kind, v any, links Linker) (any, error) {
	switch k {
	case kCoord, kNumber:
		return number(v, -MaxCoordinate, MaxCoordinate)
	case kSize:
		return number(v, -MaxSize, MaxSize)
	case kAngle:
		return number(v, -2*math.Pi*1000, 2*math.Pi*1000)
	case kUnit:
		return number(v, 0, 1)
	case kPercent:
		return number(v, 0, 100)
	case kStrokeW:
		return number(v, 0, 1000)
	case kFontSize:
		return number(v, 1, 1000)
	case kLineHeight:
		return number(v, 0.1, 10)
	case kFontFamily:
		f, err := number(v, 1, 20)
		if err == nil && f != math.Trunc(f) {
			return nil, errKind
		}
		return int64(f), err
	case kInt:
		f, err := number(v, -(1 << 53), 1<<53)
		if err == nil && f != math.Trunc(f) {
			return nil, errKind
		}
		return int64(f), err
	case kVersion:
		f, err := number(v, 0, MaxVersion)
		if err == nil && f != math.Trunc(f) {
			return nil, errKind
		}
		return int64(f), err
	case kBool:
		b, ok := v.(bool)
		if !ok {
			return nil, errKind
		}
		return b, nil
	case kNullBool:
		if v == nil {
			return nil, nil
		}
		return checkKind(key, kBool, v, links)
	case kColor:
		s, ok := v.(string)
		if ok && (hexColor.MatchString(s) || namedColors[strings.ToLower(s)]) {
			return strings.ToLower(s), nil
		}
		if key == "backgroundColor" {
			return "transparent", nil
		}
		return "#1e1e1e", nil
	case kID:
		s, ok := v.(string)
		if !ok || !idPattern.MatchString(s) || jsReserved[s] {
			return nil, errKind
		}
		return s, nil
	case kNullID:
		if v == nil {
			return nil, nil
		}
		return checkKind(key, kID, v, links)
	case kIDs:
		list, ok := v.([]any)
		if !ok {
			return nil, errKind
		}
		if len(list) > MaxListItems {
			return nil, errBound
		}
		out := make([]string, 0, len(list))
		for _, x := range list {
			s, ok := x.(string)
			if !ok || !idPattern.MatchString(s) || jsReserved[s] {
				return nil, errKind
			}
			out = append(out, s)
		}
		return out, nil
	case kIndex:
		if v == nil {
			return nil, nil
		}
		s, ok := v.(string)
		if !ok || !indexPattern.MatchString(s) {
			return nil, errKind
		}
		return s, nil
	case kEnum, kNullEnum:
		if v == nil && k == kNullEnum {
			return nil, nil
		}
		s, ok := v.(string)
		if !ok {
			return nil, errKind
		}
		for _, allowed := range enums[key] {
			if s == allowed {
				return s, nil
			}
		}
		return nil, errKind
	case kText:
		s, ok := v.(string)
		if !ok {
			return nil, errKind
		}
		if len(s) > MaxTextBytes {
			return nil, errBound
		}
		return s, nil
	case kName:
		if v == nil {
			return nil, nil
		}
		s, ok := v.(string)
		if !ok {
			return nil, errKind
		}
		if len(s) > 256 {
			return nil, errBound
		}
		return s, nil
	case kFileID:
		if v == nil {
			return nil, nil
		}
		s, ok := v.(string)
		if !ok || !fileIDPattern.MatchString(s) {
			return nil, errKind
		}
		return s, nil
	case kLink:
		s, ok := v.(string)
		if !ok {
			return nil, nil
		}
		if link, ok := links.Link(s); ok {
			return link, nil
		}
		return nil, nil
	case kRoundness:
		if v == nil {
			return nil, nil
		}
		m, ok := object(v)
		if !ok {
			return nil, errKind
		}
		t, err := number(m["type"], 1, 3)
		if err != nil || t != math.Trunc(t) {
			return nil, errKind
		}
		out := map[string]any{"type": int64(t)}
		if raw, ok := m["value"]; ok && raw != nil {
			val, err := number(raw, 0, MaxSize)
			if err != nil {
				return nil, err
			}
			out["value"] = val
		}
		return out, nil
	case kBound:
		if v == nil {
			return nil, nil
		}
		list, ok := v.([]any)
		if !ok {
			return nil, errKind
		}
		if len(list) > MaxListItems {
			return nil, errBound
		}
		out := make([]map[string]any, 0, len(list))
		for _, x := range list {
			m, ok := object(x)
			if !ok {
				return nil, errKind
			}
			id, ok := m["id"].(string)
			t, _ := m["type"].(string)
			if !ok || !idPattern.MatchString(id) || jsReserved[id] || (t != "arrow" && t != "text") {
				return nil, errKind
			}
			out = append(out, map[string]any{"id": id, "type": t})
		}
		return out, nil
	case kPoints:
		list, ok := v.([]any)
		if !ok {
			return nil, errKind
		}
		if len(list) > MaxPoints {
			return nil, errBound
		}
		out := make([][]float64, 0, len(list))
		for _, x := range list {
			p, err := point(x)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, nil
	case kPoint:
		if v == nil {
			return nil, nil
		}
		return point(v)
	case kPressures:
		list, ok := v.([]any)
		if !ok {
			return nil, errKind
		}
		if len(list) > MaxPoints {
			return nil, errBound
		}
		out := make([]float64, 0, len(list))
		for _, x := range list {
			f, err := number(x, 0, 1)
			if err != nil {
				return nil, err
			}
			out = append(out, f)
		}
		return out, nil
	case kBinding:
		if v == nil {
			return nil, nil
		}
		m, ok := object(v)
		if !ok {
			return nil, errKind
		}
		id, ok := m["elementId"].(string)
		if !ok || !idPattern.MatchString(id) || jsReserved[id] {
			return nil, errKind
		}
		out := map[string]any{"elementId": id}
		for _, f := range []string{"focus", "gap"} {
			val, err := number(m[f], -MaxCoordinate, MaxCoordinate)
			if err != nil {
				return nil, err
			}
			out[f] = val
		}
		if fp, ok := m["fixedPoint"]; ok && fp != nil {
			p, err := point(fp)
			if err != nil {
				return nil, err
			}
			out["fixedPoint"] = p
		}
		return out, nil
	case kSegments:
		if v == nil {
			return nil, nil
		}
		list, ok := v.([]any)
		if !ok {
			return nil, errKind
		}
		if len(list) > MaxListItems {
			return nil, errBound
		}
		out := make([]map[string]any, 0, len(list))
		for _, x := range list {
			m, ok := object(x)
			if !ok {
				return nil, errKind
			}
			s, err := point(m["start"])
			if err != nil {
				return nil, err
			}
			e, err := point(m["end"])
			if err != nil {
				return nil, err
			}
			i, err := number(m["index"], 0, MaxPoints)
			if err != nil || i != math.Trunc(i) {
				return nil, errKind
			}
			out = append(out, map[string]any{"start": s, "end": e, "index": int64(i)})
		}
		return out, nil
	case kScale:
		list, ok := v.([]any)
		if !ok || len(list) != 2 {
			return nil, errKind
		}
		out := make([]float64, 2)
		for i, x := range list {
			f, err := number(x, -1000, 1000)
			if err != nil {
				return nil, err
			}
			out[i] = f
		}
		return out, nil
	case kCrop:
		if v == nil {
			return nil, nil
		}
		m, ok := object(v)
		if !ok {
			return nil, errKind
		}
		out := map[string]any{}
		for _, f := range []string{"x", "y", "width", "height", "naturalWidth", "naturalHeight"} {
			val, err := number(m[f], -MaxCoordinate, MaxCoordinate)
			if err != nil {
				return nil, err
			}
			out[f] = val
		}
		return out, nil
	}
	return nil, errKind
}

// sameValue reports whether two decoded JSON values are the same value:
// numbers by value, objects by keys and values, lists item by item.
func sameValue(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, ex := x.Float64()
		fy, ey := y.Float64()
		return ex == nil && ey == nil && fx == fy
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if w, ok := y[k]; !ok || !sameValue(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !sameValue(x[i], y[i]) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}
