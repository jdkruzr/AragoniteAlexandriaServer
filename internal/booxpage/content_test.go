package booxpage

import (
	"bytes"
	"encoding/json"
	"github.com/fogleman/gg"
	pb "github.com/jdkruzr/AragoniteAlexandriaServer/internal/booxpage/proto"
	"image"
	"math"
	"strings"
	"testing"
)

func TestUniversalGeometryAndUnknownRefusal(t *testing.T) {
	geometry := map[string]any{"type": "FeatureCollection", "features": []any{map[string]any{"geometry": map[string]any{"type": "MultiPoint", "coordinates": [][]float64{{10, 10}, {40, 40}}}, "properties": map[string]any{"subType": "Rectangle", "strokeAttr": map[string]any{"enableColor": true, "color": -16777216, "width": 2}, "fillAttr": map[string]any{"enableColor": true, "color": -65536}}}}}
	b, _ := json.Marshal(geometry)
	extra, _ := json.Marshal(map[string]string{"featureCollection": string(b)})
	paths, e := parseUniversal(string(extra))
	if e != nil {
		t.Fatal(e)
	}
	dc := gg.NewContext(100, 100)
	renderUniversal(dc, &Shape{Features: paths, MatrixValues: []float64{1, 0, 30, 0, 1, 20, 0, 0, 1}})
	r, g, _, a := dc.Image().At(50, 40).RGBA()
	if r < 60000 || g > 1000 || a == 0 {
		t.Fatal("geometry misplaced or lost fill")
	}
	bad := strings.Replace(string(extra), "Rectangle", "AlienQuadrilateral", 1)
	if _, e = parseUniversal(bad); e == nil {
		t.Fatal("unknown geometry silently replaced")
	}
}
func TestOvalRadiusDrawsAsAPlainOval(t *testing.T) {
	// Seen on device: a filled oval with radius 1, which the firmware ignores.
	oval := func(kind string, radius float64) []featurePath {
		f := map[string]any{"geometry": map[string]any{"type": "MultiPoint", "coordinates": [][]float64{{0, 0}, {200, 200}}}, "properties": map[string]any{"subType": kind, "radius": radius, "strokeAttr": map[string]any{"enableColor": true, "color": -40605, "width": 4, "roundCorner": true}, "fillAttr": map[string]any{"enableColor": true, "color": -65536}}}
		b, _ := json.Marshal(map[string]any{"features": []any{f}})
		extra, _ := json.Marshal(map[string]string{"featureCollection": string(b)})
		paths, e := parseUniversal(string(extra))
		if e != nil {
			t.Fatal(e)
		}
		return paths
	}
	draw := func(paths []featurePath) []byte {
		dc := gg.NewContext(100, 100)
		renderUniversal(dc, &Shape{Features: paths, MatrixValues: []float64{0.4, 0, 10, 0, 0.4, 10, 0, 0, 1}})
		return dc.Image().(*image.RGBA).Pix
	}
	if !bytes.Equal(draw(oval("Oval", 1)), draw(oval("Oval", 0))) {
		t.Fatal("radius changed the oval")
	}
	if !bytes.Equal(draw(oval("Circle", 1)), draw(oval("Oval", 0))) {
		t.Fatal("circle did not follow transformed oval bounds")
	}
}
func TestWaveFollowsFirmwareConstruction(t *testing.T) {
	// Width 2: period 16+4=20, control height 10+1=11, so the curve peaks
	// at 5.5. 100 units is exactly five periods and ends on the end point.
	pts, e := wavePoints([]float64{0, 0}, []float64{100, 0}, 16, 10, 2)
	if e != nil || len(pts) < 2 {
		t.Fatal(e, len(pts))
	}
	hi, lo := 0., 0.
	for _, p := range pts {
		hi, lo = max(hi, p[1]), min(lo, p[1])
	}
	end := pts[len(pts)-1]
	if math.Abs(hi-5.5) > 0.05 || math.Abs(lo+5.5) > 0.05 || math.Abs(end[0]-100) > 0.01 || math.Abs(end[1]) > 0.01 || pts[8][1] <= 0 {
		t.Fatal(hi, lo, end, pts[8])
	}
	// A vertical line turns the wave about its start.
	pts, _ = wavePoints([]float64{10, 10}, []float64{10, 110}, 16, 10, 2)
	if end = pts[len(pts)-1]; math.Abs(end[0]-10) > 0.01 || math.Abs(end[1]-110) > 0.01 {
		t.Fatal(end)
	}
	// Seen on device: a 0.43-unit line with wavyLength 0.22 and a 157-unit
	// peak. The firmware cuts its one period to the line's share of the
	// curve, so only a short stub is drawn, never the full 160-unit swing.
	pts, e = wavePoints([]float64{0, 0}, []float64{0.41192627, 0.13441467}, 0.21665096, 156.68134, 11.163106)
	if e != nil || len(pts) < 2 {
		t.Fatal(e, pts)
	}
	for _, p := range pts {
		if math.Hypot(p[0], p[1]) > 10 {
			t.Fatal("stub overshoots", p)
		}
	}
	if _, e = wavePoints([]float64{0, 0}, []float64{1e6, 0}, 0, 1, 0.1); e == nil {
		t.Fatal("unbounded wave accepted")
	}
}
func TestTextExtractionAndPositioning(t *testing.T) {
	if got := plainHTML(`<p>Hello<br>world</p><script>private exploit</script><p>&amp; friends</p>`); strings.Contains(got, "exploit") || !strings.Contains(got, "& friends") {
		t.Fatal(got)
	}
	sp := &pb.ShapeInfoProto{UniqueId: "text", ShapeType: 16, Color: -16777216, Text: "Readable", BoundingRect: `{"left":10,"top":10,"right":90,"bottom":50}`, TextStyle: `{"textSize":16,"textSpacing":1}`}
	raw := shapeZip(t, sp)
	p, w, e := ShapePage(metaFixture(), "page", []string{"shape/page#a.zip"}, func(string) ([]byte, error) { return raw, nil })
	if e != nil || len(w) > 0 || len(p.Notices) != 1 || len(p.Texts) != 1 {
		t.Fatal(e, w, p)
	}
	dc := gg.NewContext(100, 100)
	if e = drawTextShape(dc, p.Shapes[0]); e != nil {
		t.Fatal(e)
	}
	n := 0
	for y := 10; y < 50; y++ {
		for x := 10; x < 90; x++ {
			_, _, _, a := dc.Image().At(x, y).RGBA()
			if a > 0 {
				n++
			}
		}
	}
	if n < 50 {
		t.Fatal("text blank")
	}
}
func TestNoInventedPolygonBoundingBox(t *testing.T) {
	sp := &pb.ShapeInfoProto{UniqueId: "poly", ShapeType: 17, BoundingRect: `{"left":1,"top":1,"right":90,"bottom":90}`}
	raw := shapeZip(t, sp)
	p, w, e := ShapePage(metaFixture(), "page", []string{"shape/page#a.zip"}, func(string) ([]byte, error) { return raw, nil })
	if e != nil || len(w) == 0 || len(p.Shapes) != 0 {
		t.Fatal("unsupported polygon became a box", e, w)
	}
}

func TestCrossPageReferenceAndDanglingTarget(t *testing.T) {
	m := metaFixture()
	m.NotePageInfo.PageInfoMap["source"] = PageInfo{Width: 100, Height: 100}
	src := &pb.ShapeInfoProto{UniqueId: "target", ShapeType: 1, Color: -16777216, Thickness: 2, BoundingRect: `{"left":1,"top":1,"right":10,"bottom":10}`, MatrixValues: `[2,0,0,0,2,0,0,0,1]`}
	ref := &pb.ShapeInfoProto{UniqueId: "ref", ShapeType: 2000, ConnectionBean: `{"shapeReferenceBean":{"pageId":"source","shapeId":"target","matrixValues":[1,0,30,0,1,20,0,0,1]}}`}
	a := map[string][]byte{"shape/source#a.zip": shapeZip(t, src), "shape/page#a.zip": shapeZip(t, ref)}
	p, w, e := ShapePage(m, "page", []string{"shape/source#a.zip", "shape/page#a.zip"}, func(k string) ([]byte, error) { return a[k], nil })
	if e != nil || len(w) > 0 || len(p.Shapes) != 1 {
		t.Fatal(e, w)
	}
	s := p.Shapes[0]
	if s.UniqueID != "ref" || s.MatrixValues[0] != 2 || s.MatrixValues[2] != 30 {
		t.Fatal("reference transform or identity lost")
	}
	delete(a, "shape/source#a.zip")
	p, w, e = ShapePage(m, "page", []string{"shape/page#a.zip"}, func(k string) ([]byte, error) { return a[k], nil })
	if e != nil || len(w) == 0 || len(p.Shapes) != 0 {
		t.Fatal("dangling reference silently accepted", e, w)
	}
}

func inked(dc *gg.Context, x0, y0, x1, y1 int) int {
	n := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if _, _, _, a := dc.Image().At(x, y).RGBA(); a > 0 {
				n++
			}
		}
	}
	return n
}

func TestTextBoxesGrowAndVerticalText(t *testing.T) {
	// Two lines in a box one line tall: the second line is drawn below it.
	tall := &Shape{ShapeType: 16, Color: -16777216, Text: "Garden shed", BoundingRect: &Rect{Left: 10, Top: 10, Right: 90, Bottom: 30}, TextStyle: textStyle{TextSize: 16, TextSpacing: 1}}
	dc := gg.NewContext(200, 200)
	if e := drawTextShape(dc, tall); e != nil || inked(dc, 10, 32, 90, 60) == 0 {
		t.Fatal("second line clipped", e)
	}
	vertical := func(text string) (*gg.Context, *Page) {
		t.Helper()
		sp := &pb.ShapeInfoProto{UniqueId: "v", ShapeType: 16, Color: -16777216, Text: text, BoundingRect: `{"left":160,"top":10,"right":190,"bottom":80}`, TextStyle: `{"textSize":16,"textSpacing":1,"orientation":1,"vertical":true}`}
		raw := shapeZip(t, sp)
		p, w, e := ShapePage(metaFixture(), "page", []string{"shape/page#a.zip"}, func(string) ([]byte, error) { return raw, nil })
		if e != nil || len(w) > 0 || len(p.Notices) != 2 {
			t.Fatal(e, w, p.Notices)
		}
		dc := gg.NewContext(200, 200)
		if e = drawTextShape(dc, p.Shapes[0]); e != nil {
			t.Fatal(e)
		}
		return dc, p
	}
	// Latin text turns sideways and shrinks to fit the box: "10G Ethernet"
	// becomes two columns inside it, "10G" (short) at the right edge and
	// "Ethernet" running further down to its left.
	dc, _ = vertical("10G Ethernet")
	if inked(dc, 176, 10, 190, 40) == 0 || inked(dc, 176, 50, 190, 80) != 0 || inked(dc, 160, 50, 175, 80) == 0 || inked(dc, 0, 0, 159, 200) != 0 || inked(dc, 0, 81, 200, 200) != 0 {
		t.Fatal("sideways columns misplaced")
	}
	// CJK characters stand upright, four to a 70 px column.
	dc, _ = vertical("縦書きの文字です")
	if inked(dc, 0, 0, 140, 200) != 0 {
		t.Fatal("upright columns misplaced")
	}

}
