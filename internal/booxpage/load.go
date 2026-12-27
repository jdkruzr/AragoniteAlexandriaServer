package booxpage

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"

	pb "github.com/jdkruzr/AragoniteAlexandriaServer/internal/booxpage/proto"
	"google.golang.org/protobuf/proto"
)

// Load reads only immutable, verified objects selected by the caller's snapshot.
// Absence is an error, never proof that the native page was blank.
type Load func(string) ([]byte, error)
type Layer struct {
	ID   int32 `json:"id"`
	Show bool  `json:"show"`
}
type PageInfo struct {
	Width, Height float64
	LayerList     []Layer
}
type Metadata struct {
	VirtualPages         map[string]*pb.VirtualPage `json:"-"`
	RemovePageList       json.RawMessage
	Encryption           struct{ EncryptionType int }
	UniqueID             string `json:"uniqueId"`
	Title                string
	ParentUniqueID       string
	Type, Status         int
	CreatedAt, UpdatedAt int64 // milliseconds since the epoch
	ActiveScene          int
	PageNameList         json.RawMessage
	RichTextPageNameList json.RawMessage
	NotePageInfo         struct {
		PageInfoMap      map[string]PageInfo
		DefaultPageRect  Rect
		CanvasExpandType string
	}
}

func PageIDs(raw json.RawMessage) []string {
	var ids []string
	if json.Unmarshal(raw, &ids) == nil {
		return ids
	}
	var wrapped struct{ PageNameList []string }
	if json.Unmarshal(raw, &wrapped) == nil {
		return wrapped.PageNameList
	}
	var text string
	if json.Unmarshal(raw, &text) == nil && len(text) > 0 && text[0] != '"' {
		return PageIDs(json.RawMessage(text))
	}
	return nil
}

// pageShapes merges a page's shape archives the native way: the newest record
// per shape wins, and equal times with different records are refused. Zeroed
// pen-session archives are counted (emptyAt is the earliest), not read.
func pageShapes(id string, keys []string, load Load) (winners map[string]*pb.ShapeInfoProto, emptySessions int, emptyAt int64, err error) {
	winners = map[string]*pb.ShapeInfoProto{}
	sort.Strings(keys)
	count := 0
	decodedBytes := 0
	for _, key := range keys {
		if !strings.HasPrefix(key, "shape/"+id+"#") || !strings.HasSuffix(key, ".zip") {
			continue
		}
		raw, err := load(key)
		if err != nil {
			return nil, 0, 0, unavailable("shape archive unavailable or failed verification")
		}
		// The firmware sometimes leaves a pen session's archive all zeros on
		// the device; the rest of the page is still good.
		if len(raw) > 0 && len(bytes.Trim(raw, "\x00")) == 0 {
			emptySessions++
			if at := sessionTime(key); emptyAt == 0 || (at > 0 && at < emptyAt) {
				emptyAt = at
			}
			continue
		}
		z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return nil, 0, 0, fmt.Errorf("invalid shape archive")
		}
		for _, f := range z.File {
			if f.FileInfo().IsDir() {
				continue
			}
			if f.UncompressedSize64 > 16<<20 {
				return nil, 0, 0, fmt.Errorf("shape archive exceeds preview limit")
			}
			b, e := readEntry(f, 16<<20)
			if e != nil {
				return nil, 0, 0, fmt.Errorf("unreadable shape archive")
			}
			decodedBytes += len(b)
			if decodedBytes > 128<<20 {
				return nil, 0, 0, fmt.Errorf("expanded shape data exceeds preview limit")
			}
			var list pb.ShapeInfoProtoList
			if proto.Unmarshal(b, &list) != nil {
				return nil, 0, 0, fmt.Errorf("invalid shape metadata")
			}
			for i, s := range list.Proto {
				// Whole-page rewrites repeat every shape, so the record
				// ceiling is generous; the shape limit counts distinct shapes.
				count++
				if count > 500000 {
					return nil, 0, 0, fmt.Errorf("page exceeds preview record limit")
				}
				if s.UniqueId == "" {
					if i > 0 && supersededLine(s, list.Proto[i-1]) {
						continue
					}
					return nil, 0, 0, fmt.Errorf("shape identity missing")
				}
				old := winners[s.UniqueId]
				if old == nil && len(winners) >= 50000 {
					return nil, 0, 0, fmt.Errorf("page exceeds preview shape limit")
				}
				if old == nil || s.UpdatedAt > old.UpdatedAt {
					winners[s.UniqueId] = s
				} else if s.UpdatedAt == old.UpdatedAt && !proto.Equal(s, old) {
					return nil, 0, 0, fmt.Errorf("ambiguous shape versions; preview withheld")
				}
			}
		}
	}
	return winners, emptySessions, emptyAt, nil
}

// PageShapes is a page's current shapes, removed ones included, merged across
// all its archives.
func PageShapes(id string, keys []string, load Load) (map[string]*pb.ShapeInfoProto, error) {
	winners, _, _, err := pageShapes(id, append([]string(nil), keys...), load)
	return winners, err
}

func ShapePage(meta Metadata, id string, keys []string, load Load) (*Page, []string, error) {
	return shapePage(meta, id, keys, load, map[string]bool{})
}
func shapePage(meta Metadata, id string, keys []string, load Load, visiting map[string]bool) (*Page, []string, error) {
	if visiting[id] || len(visiting) >= 4 {
		return nil, nil, fmt.Errorf("Cyclic or excessive page references.")
	}
	visiting[id] = true
	defer delete(visiting, id)

	info := meta.NotePageInfo.PageInfoMap[id]
	w, h := info.Width, info.Height
	if w <= 0 || h <= 0 {
		w = meta.NotePageInfo.DefaultPageRect.Right - meta.NotePageInfo.DefaultPageRect.Left
		h = meta.NotePageInfo.DefaultPageRect.Bottom - meta.NotePageInfo.DefaultPageRect.Top
	}
	if !finite(w) || !finite(h) || w < 1 || h < 1 || w > 8192 || h > 8192 || w*h > 20e6 {
		return nil, nil, fmt.Errorf("page dimensions unavailable or too large")
	}
	p := &Page{PageID: id, Width: w, Height: h}
	var warnings []string
	bg, bgErr := backgroundFor(meta, id, keys, load)
	p.Background = bg
	if bgErr != nil {
		warnings = append(warnings, bgErr.Error())
	}
	if meta.Encryption.EncryptionType != 0 {
		return nil, nil, fmt.Errorf("encrypted notebook preview is not supported")
	}
	if meta.ActiveScene < 0 || meta.ActiveScene > 4 {
		return nil, nil, fmt.Errorf("this notebook uses an unsupported native layout")
	}
	if meta.ActiveScene == 1 {
		warnings = append(warnings, RichTextNotebookWarning)
	}
	if meta.ActiveScene == 2 {
		// The meeting panel holds audio and its transcript; the handwriting
		// pages themselves are ordinary.
		p.Notices = append(p.Notices, "Meeting notebook: the audio and transcript panel isn't shown.")
	}
	if meta.ActiveScene == 4 {
		p.Notices = append(p.Notices, "Draft notebook: the preview grows to fit ink beyond the page.")
	}
	if meta.NotePageInfo.CanvasExpandType != "" && meta.NotePageInfo.CanvasExpandType != "DEFAULT" {
		warnings = append(warnings, "Expanded canvas layout has not been qualified; this preview may be cropped.")
	}
	winners, emptySessions, emptyAt, err := pageShapes(id, keys, load)
	if err != nil {
		return nil, nil, err
	}
	layerOrder := map[int32]int{}
	hidden := map[int32]bool{}
	for i, l := range info.LayerList {
		layerOrder[l.ID] = i
		hidden[l.ID] = !l.Show
	}
	points := map[string]map[string][]TinyPoint{}
	totalPoints := 0
	ordered := make([]*pb.ShapeInfoProto, 0, len(winners))
	for _, sp := range winners {
		ordered = append(ordered, sp)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.CreatedAt != b.CreatedAt {
			return a.CreatedAt < b.CreatedAt
		}
		return a.UniqueId < b.UniqueId
	})
	// Attribute each new warning to the shape being processed; the check runs
	// at the next iteration because the loop body exits with continue.
	var current *pb.ShapeInfoProto
	before := len(warnings)
	attribute := func() {
		if current != nil {
			for _, w := range warnings[before:] {
				p.Issues = append(p.Issues, Issue{ShapeID: current.UniqueId, ShapeType: current.ShapeType, Warning: w, Summary: summarize(current)})
			}
		}
		before = len(warnings)
	}
	for _, sp := range ordered {
		attribute()
		current = sp
		if sp.ShapeStatus != 0 || hidden[sp.Zorder] {
			continue
		}

		// Markers lie under the writing unless the owner set them over it
		// (KEY_UNDER_CONTENT, default true for markers in the firmware).
		underContent := sp.ShapeType == shapeMarker
		if sp.OptionsRepo != "" {
			var options struct{ Repo map[string]json.RawMessage }
			if json.Unmarshal([]byte(sp.OptionsRepo), &options) != nil {
				return nil, nil, fmt.Errorf("invalid shape options")
			}
			visible := true
			transparent := false
			if raw, ok := options.Repo["KEY_IS_VISIBLE"]; ok {
				if json.Unmarshal(raw, &visible) != nil {
					return nil, nil, fmt.Errorf("unsupported visibility option")
				}
			}
			if raw, ok := options.Repo["KEY_UNDER_CONTENT"]; ok {
				if json.Unmarshal(raw, &underContent) != nil {
					return nil, nil, fmt.Errorf("unsupported under-content option")
				}
			}
			if raw, ok := options.Repo["KEY_IS_TRANSPARENT"]; ok {
				if json.Unmarshal(raw, &transparent) != nil {
					return nil, nil, fmt.Errorf("unsupported transparency option")
				}
			}
			if !visible {
				continue
			}
			if transparent {
				warnings = append(warnings, "Transparent erasure compositing is not rendered yet.")
				continue
			}
		}
		if len(info.LayerList) > 0 {
			if _, ok := layerOrder[sp.Zorder]; !ok {
				warnings = append(warnings, "A shape references an unknown layer.")
			}
		}
		s := &Shape{UniqueID: sp.UniqueId, ShapeType: sp.ShapeType, Color: sp.Color, FillColor: sp.FillColor, Thickness: sp.Thickness, ZOrder: sp.Zorder, Text: sp.Text, RevisionID: sp.RevisionId, UnderContent: underContent && sp.ShapeType == shapeMarker, CreatedAt: sp.CreatedAt, UpdatedAt: sp.UpdatedAt}
		if sp.BoundingRect != "" {
			if json.Unmarshal([]byte(sp.BoundingRect), &s.BoundingRect) != nil {
				return nil, nil, fmt.Errorf("invalid shape bounds")
			}
		}
		if s.BoundingRect != nil {
			b := s.BoundingRect
			for _, v := range []float64{b.Left, b.Top, b.Right, b.Bottom} {
				if !finite(v) || math.Abs(v) > 1e6 {
					return nil, nil, fmt.Errorf("invalid shape bounds")
				}
			}
		}
		if sp.MatrixValues != "" {
			if json.Unmarshal([]byte(sp.MatrixValues), &s.MatrixValues) != nil {
				var wrapped struct{ Values []float64 }
				if json.Unmarshal([]byte(sp.MatrixValues), &wrapped) != nil {
					return nil, nil, fmt.Errorf("unsupported shape transform")
				}
				s.MatrixValues = wrapped.Values
			}
			if len(s.MatrixValues) != 9 {
				return nil, nil, fmt.Errorf("unsupported shape transform")
			}
			for _, v := range s.MatrixValues {
				if !finite(v) || math.Abs(v) > 1e7 {
					return nil, nil, fmt.Errorf("invalid shape transform")
				}
			}
			if s.MatrixValues[6] != 0 || s.MatrixValues[7] != 0 || s.MatrixValues[8] != 1 {
				return nil, nil, fmt.Errorf("perspective transform unsupported")
			}
		}
		if !finite(float64(s.Thickness)) || s.Thickness < 0 || s.Thickness > 10000 {
			return nil, nil, fmt.Errorf("invalid pen width")
		}
		if scribbleTypes[s.ShapeType] || s.ShapeType == 37 || polygonSides[s.ShapeType] > 0 {
			if len(sp.PointList) > 0 {
				if (len(sp.PointList)-4)%16 != 0 {
					return nil, nil, fmt.Errorf("invalid inline points")
				}
				s.Points = decodeTinyPoints(sp.PointList)
			} else {
				if s.RevisionID == "" {
					return nil, nil, fmt.Errorf("stroke point reference missing")
				}
				key := "point/" + id + "#" + s.RevisionID + "#points"
				pt, ok := points[key]
				if !ok {
					b, e := load(key)
					if e != nil {
						return nil, nil, unavailable("stroke points have not arrived or failed verification")
					}
					pt, e = parsePointFile(b)
					if e != nil {
						return nil, nil, e
					}
					points[key] = pt
				}
				var exists bool
				s.Points, exists = pt[s.UniqueID]
				if !exists {
					return nil, nil, fmt.Errorf("stroke is missing from its point file")
				}
			}
			if s.ShapeType == 37 && len(s.Points)%2 != 0 {
				return nil, nil, fmt.Errorf("invalid fill rectangle points")
			}
			if polygonSides[s.ShapeType] > 0 && len(s.Points) < 2 {
				warnings = append(warnings, "A regular polygon is missing its corner points.")
				continue
			}
			totalPoints += len(s.Points)
			if totalPoints > 500000 {
				return nil, nil, fmt.Errorf("page exceeds preview point limit")
			}
			if len(s.Points) == 0 {
				return nil, nil, fmt.Errorf("stroke contains no points")
			}
			for _, pt := range s.Points {
				if !finite(float64(pt.X)) || !finite(float64(pt.Y)) || math.Abs(float64(pt.X)) > 1e7 || math.Abs(float64(pt.Y)) > 1e7 {
					return nil, nil, fmt.Errorf("invalid point coordinate")
				}
			}
		} else if s.ShapeType == 2000 {
			var ref struct {
				ShapeReferenceBean struct {
					PageID, ShapeID string
					MatrixValues    []float64
				}
			}
			if json.Unmarshal([]byte(sp.ConnectionBean), &ref) != nil || ref.ShapeReferenceBean.PageID == "" || ref.ShapeReferenceBean.ShapeID == "" {
				warnings = append(warnings, "Reference shape target is unavailable.")
				continue
			}
			r := ref.ShapeReferenceBean
			var target *Shape
			if r.PageID == id {
				for _, candidate := range p.Shapes {
					if candidate.UniqueID == r.ShapeID {
						target = candidate
						break
					}
				}
			} else {
				page, _, err := shapePage(meta, r.PageID, keys, load, visiting)
				if err == nil {
					for _, candidate := range page.Shapes {
						if candidate.UniqueID == r.ShapeID {
							target = candidate
							break
						}
					}
				}
			}
			if target == nil {
				warnings = append(warnings, "Reference shape target could not be decoded.")
				continue
			}
			combined, err := composeAffine(r.MatrixValues, target.MatrixValues)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			copy := *target
			copy.UniqueID = s.UniqueID
			copy.ZOrder = s.ZOrder
			copy.MatrixValues = combined
			s = &copy
			totalPoints += len(s.Points)
			if totalPoints > 500000 {
				return nil, nil, fmt.Errorf("page exceeds preview point limit")
			}
			if s.Text != "" {
				p.Texts = append(p.Texts, s.Text)
			}
		} else if s.ShapeType == 6 || s.ShapeType == 16 {
			if len(s.Text) > 65536 || len(sp.RichText) > 1<<20 {
				return nil, nil, fmt.Errorf("text exceeds preview limit")
			}
			if s.Text == "" && sp.RichText != "" {
				s.Text = plainHTML(sp.RichText)
			}
			if s.Text != "" {
				p.Texts = append(p.Texts, s.Text)
			}
			if json.Unmarshal([]byte(sp.TextStyle), &s.TextStyle) != nil || !finite(s.TextStyle.TextSize) || s.TextStyle.TextSize <= 0 || s.TextStyle.TextSize > 1000 || !finite(s.TextStyle.TextSpacing) || s.TextStyle.TextSpacing < 0 || s.TextStyle.TextSpacing > 100 || s.TextStyle.Orientation < 0 || s.TextStyle.Orientation > 1 || s.TextStyle.TextBorder != 0 || s.TextStyle.PaddingStart < 0 || s.TextStyle.PaddingEnd < 0 {
				warnings = append(warnings, "Text styling is unsupported; readable text is shown separately.")
				continue
			}
			p.Notices = append(p.Notices, "Text uses a substitute font; native typography and rich spans may differ.")
			if s.TextStyle.Orientation == 1 {
				p.Notices = append(p.Notices, "Vertical text is drawn top to bottom in right-to-left columns, Latin text turned sideways; spacing may differ.")
			}
		} else if s.ShapeType == 29 {
			var extra struct{ TextContent string }
			_ = json.Unmarshal([]byte(sp.Extra), &extra)
			text := extra.TextContent
			if text == "" {
				var ref struct{ RelativePath string }
				if json.Unmarshal([]byte(sp.Resource), &ref) == nil && ref.RelativePath != "" {
					if b, e := load("resource/data/" + strings.TrimPrefix(ref.RelativePath, "/")); e == nil && len(b) <= 1<<20 {
						text = RichText(b)
					}
				}
			}
			if text != "" {
				p.Texts = append(p.Texts, text)
			}
			warnings = append(warnings, "Rich-text layout is not reproduced; available text is shown separately.")
			continue
		} else if s.ShapeType == 40 {
			features, err := parseUniversal(sp.Extra)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			s.Features = features
		} else if s.ShapeType == shapeAudio {
			ref, err := audioShape(sp.Resource)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			ref.ShapeID = s.UniqueID
			p.Audio = append(p.Audio, ref)
		} else if s.ShapeType == 19 {
			var ref struct{ RelativePath string }
			if json.Unmarshal([]byte(sp.Resource), &ref) != nil || ref.RelativePath == "" {
				return nil, nil, fmt.Errorf("image reference unavailable")
			}
			s.ImagePath = "resource/data/" + strings.TrimPrefix(ref.RelativePath, "/")
		} else if s.ShapeType == shapeBookmark {
			// A navigation marker, not content; keep its label as page text.
			var extra struct{ TextContent string }
			if json.Unmarshal([]byte(sp.Extra), &extra) == nil && strings.TrimSpace(extra.TextContent) != "" {
				p.Texts = append(p.Texts, extra.TextContent)
			}
			p.Notices = append(p.Notices, "Bookmarks aren't drawn.")
			continue
		} else if !geometricTypes[s.ShapeType] {
			if (s.ShapeType == 6 || s.ShapeType == 16 || s.ShapeType == 29) && s.Text != "" {
				p.Texts = append(p.Texts, s.Text)
			}
			warnings = append(warnings, fmt.Sprintf("Native shape type %d is not rendered yet.", s.ShapeType))
			continue
		}
		p.Shapes = append(p.Shapes, s)
	}
	attribute()
	// Draft notebooks share one canvas whose ink can run past the stored page
	// size; grow the page to fit rather than crop it.
	if meta.ActiveScene == 4 {
		for _, sh := range p.Shapes {
			if b := sh.BoundingRect; b != nil && b.Right <= 20000 && b.Bottom <= 20000 {
				p.Width, p.Height = max(p.Width, math.Ceil(b.Right)+20), max(p.Height, math.Ceil(b.Bottom)+20)
			}
		}
	}
	sort.Slice(p.Shapes, func(i, j int) bool {
		a, b := p.Shapes[i], p.Shapes[j]
		if layerOrder[a.ZOrder] != layerOrder[b.ZOrder] {
			return layerOrder[a.ZOrder] < layerOrder[b.ZOrder]
		}
		aa, bb := winners[a.UniqueID], winners[b.UniqueID]
		if aa.CreatedAt != bb.CreatedAt {
			return aa.CreatedAt < bb.CreatedAt
		}
		return a.UniqueID < b.UniqueID
	})
	if emptySessions > 0 {
		recovered, err := recoverEmptySessions(id, keys, load, winners, emptyAt, &totalPoints)
		if err != nil {
			return nil, nil, err
		}
		p.Shapes = append(p.Shapes, recovered...)
		switch {
		case len(recovered) > 0:
			p.Notices = append(p.Notices, "Some pen sessions on this page are empty on the device; their strokes were recovered from point data with the pen used just before, so color and width may differ.")
		case emptySessions == 1:
			p.Notices = append(p.Notices, "1 pen session on this page is empty on the device; its ink is missing here.")
		default:
			p.Notices = append(p.Notices, fmt.Sprintf("%d pen sessions on this page are empty on the device; their ink is missing here.", emptySessions))
		}
	}
	textBytes := 0
	for _, text := range p.Texts {
		textBytes += len(text)
	}
	if textBytes > 1<<20 {
		return nil, nil, fmt.Errorf("page text exceeds preview limit")
	}
	sort.Strings(p.Notices)
	p.Notices = compact(p.Notices)
	sort.Strings(warnings)
	warnings = compact(warnings)
	return p, warnings, nil
}
func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func compact(s []string) []string {
	var out []string
	for _, v := range s {
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}
	return out
}

// Some pen sessions contain a named line immediately followed by its
// older, anonymous draft. Never invent an ID or merge across sessions.
func supersededLine(draft, named *pb.ShapeInfoProto) bool {
	if draft.ShapeType != 40 || draft.ShapeStatus != 0 || draft.CreatedAt <= 0 ||
		draft.UpdatedAt < draft.CreatedAt || draft.RevisionId == "" || draft.InfoRevisionId == "" ||
		named.UniqueId == "" || named.UpdatedAt <= draft.UpdatedAt {
		return false
	}
	a := proto.Clone(draft).(*pb.ShapeInfoProto)
	a.UniqueId, a.UpdatedAt, a.Extra = named.UniqueId, named.UpdatedAt, named.Extra
	if !proto.Equal(a, named) {
		return false
	}
	x, y := lineData(draft.Extra), lineData(named.Extra)
	return x != nil && reflect.DeepEqual(x, y)
}

// Compare the entire line except Android path caches and the source tool
// tag. Keep coordinates, styling, text and unknown fields in the comparison.
func lineData(raw string) map[string]any {
	var extra, fc map[string]any
	if len(raw) > 2<<20 || json.Unmarshal([]byte(raw), &extra) != nil {
		return nil
	}
	encoded, _ := extra["featureCollection"].(string)
	if json.Unmarshal([]byte(encoded), &fc) != nil {
		return nil
	}
	features, _ := fc["features"].([]any)
	if len(features) != 1 {
		return nil
	}
	feature, _ := features[0].(map[string]any)
	geometry, _ := feature["geometry"].(map[string]any)
	coords, _ := geometry["coordinates"].([]any)
	if geometry["type"] != "LineString" || len(coords) != 2 {
		return nil
	}
	for _, part := range []map[string]any{fc, feature, geometry} {
		delete(part, "fillPath")
	}
	delete(geometry, "fromShapeType")
	extra["featureCollection"] = fc
	return extra
}
