package main

import (
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

var (
	inkColor   = color.RGBA{64, 64, 64, 255}
	gridColor  = color.RGBA{190, 190, 190, 255}
	paperColor = color.RGBA{255, 255, 255, 255}
	sheetColor = color.RGBA{238, 238, 238, 255}
	flagColor  = color.RGBA{200, 0, 0, 255}
	faintColor = color.RGBA{215, 215, 215, 255}
)

var roleNames = []string{"NONE", "INNER WALL", "OUTER WALL", "OVERHANG WALL", "SPARSE INFILL", "SOLID INFILL", "TOP SURFACE", "BOTTOM SURFACE", "IRONING", "BRIDGE", "INTERNAL BRIDGE", "GAP INFILL", "SKIRT", "BRIM", "SUPPORT", "SUPPORT INTERFACE", "SUPPORT TRANSITION", "PRIME TOWER", "CUSTOM", "MULTIPLE"}

var rolePalette = []color.RGBA{{150, 150, 150, 255}, {217, 119, 6, 255}, {220, 38, 38, 255}, {29, 78, 216, 255}, {127, 29, 29, 255}, {162, 28, 175, 255}, {109, 40, 217, 255}, {14, 116, 144, 255}, {190, 24, 93, 255}, {2, 132, 199, 255}, {15, 118, 110, 255}, {202, 138, 4, 255}, {115, 115, 115, 255}, {22, 163, 74, 255}, {101, 163, 13, 255}, {77, 124, 15, 255}, {132, 204, 22, 255}, {180, 83, 9, 255}, {82, 82, 82, 255}, {64, 64, 64, 255}}

var extruderPalette = []color.RGBA{{29, 78, 216, 255}, {220, 38, 38, 255}, {22, 163, 74, 255}, {217, 119, 6, 255}, {147, 51, 234, 255}, {14, 116, 144, 255}, {190, 24, 93, 255}, {82, 82, 82, 255}}

var rampStops = []color.RGBA{{68, 1, 84, 255}, {59, 82, 139, 255}, {33, 145, 140, 255}, {94, 201, 98, 255}, {253, 231, 37, 255}}

func ramp(t float64) color.RGBA {
	t = math.Min(math.Max(t, 0), 1) * float64(len(rampStops)-1)
	i := min(int(t), len(rampStops)-2)
	f := t - float64(i)
	a, b := rampStops[i], rampStops[i+1]
	mix := func(x, y uint8) uint8 { return uint8(float64(x)*(1-f) + float64(y)*f) }
	return color.RGBA{mix(a.R, b.R), mix(a.G, b.G), mix(a.B, b.B), 255}
}

var glyphData = []string{
	"0 0E 11 13 15 19 11 0E", "1 04 0C 04 04 04 04 0E", "2 0E 11 01 02 04 08 1F", "3 1F 02 04 02 01 11 0E", "4 02 06 0A 12 1F 02 02",
	"5 1F 10 1E 01 01 11 0E", "6 06 08 10 1E 11 11 0E", "7 1F 01 02 04 08 08 08", "8 0E 11 11 0E 11 11 0E", "9 0E 11 11 0F 01 02 0C",
	"A 0E 11 11 1F 11 11 11", "B 1E 11 11 1E 11 11 1E", "C 0E 11 10 10 10 11 0E", "D 1E 11 11 11 11 11 1E", "E 1F 10 10 1E 10 10 1F",
	"F 1F 10 10 1E 10 10 10", "G 0E 11 10 17 11 11 0F", "H 11 11 11 1F 11 11 11", "I 0E 04 04 04 04 04 0E", "J 07 02 02 02 02 12 0C",
	"K 11 12 14 18 14 12 11", "L 10 10 10 10 10 10 1F", "M 11 1B 15 15 11 11 11", "N 11 11 19 15 13 11 11", "O 0E 11 11 11 11 11 0E",
	"P 1E 11 11 1E 10 10 10", "Q 0E 11 11 11 15 12 0D", "R 1E 11 11 1E 14 12 11", "S 0F 10 10 0E 01 01 1E", "T 1F 04 04 04 04 04 04",
	"U 11 11 11 11 11 11 0E", "V 11 11 11 11 11 0A 04", "W 11 11 11 15 15 15 0A", "X 11 11 0A 04 0A 11 11", "Y 11 11 0A 04 04 04 04",
	"Z 1F 01 02 04 08 10 1F", ". 00 00 00 00 00 0C 0C", "- 00 00 00 1F 00 00 00", ": 00 0C 0C 00 0C 0C 00", "/ 01 01 02 04 08 10 10",
	"% 18 19 02 04 08 13 03", "= 00 00 1F 00 1F 00 00", "( 02 04 08 08 08 04 02", ") 08 04 02 02 02 04 08", ", 00 00 00 00 0C 04 08",
	"_ 00 00 00 00 00 00 1F", "+ 00 04 04 1F 04 04 00",
}

var glyphs = func() map[byte][7]uint8 {
	out := map[byte][7]uint8{}
	for _, g := range glyphData {
		f := strings.Fields(g)
		var rows [7]uint8
		for i := range rows {
			v, _ := strconv.ParseUint(f[1+i], 16, 8)
			rows[i] = uint8(v)
		}
		out[f[0][0]] = rows
	}
	return out
}()

type canvas struct {
	img  *image.RGBA
	clip image.Rectangle
}

func newCanvas(w, h int) *canvas {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	c := &canvas{img: img, clip: img.Bounds()}
	c.fill(img.Bounds(), sheetColor)
	return c
}

func (c *canvas) fill(r image.Rectangle, col color.RGBA) {
	r = r.Intersect(c.img.Bounds())
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			c.img.SetRGBA(x, y, col)
		}
	}
}

func (c *canvas) blend(x, y int, col color.RGBA, a float64) {
	if a <= 0 || !image.Pt(x, y).In(c.clip) {
		return
	}
	a = math.Min(a, 1)
	p := c.img.Pix[c.img.PixOffset(x, y):]
	p[0] = uint8(float64(p[0])*(1-a) + float64(col.R)*a)
	p[1] = uint8(float64(p[1])*(1-a) + float64(col.G)*a)
	p[2] = uint8(float64(p[2])*(1-a) + float64(col.B)*a)
	p[3] = 255
}

func (c *canvas) line(x0, y0, x1, y1, w float64, col color.RGBA) {
	reach := w/2 + 1
	px0, px1 := int(math.Floor(math.Min(x0, x1)-reach)), int(math.Ceil(math.Max(x0, x1)+reach))
	py0, py1 := int(math.Floor(math.Min(y0, y1)-reach)), int(math.Ceil(math.Max(y0, y1)+reach))
	px0, py0, px1, py1 = max(px0, c.clip.Min.X), max(py0, c.clip.Min.Y), min(px1, c.clip.Max.X-1), min(py1, c.clip.Max.Y-1)
	dx, dy := x1-x0, y1-y0
	l2 := dx*dx + dy*dy
	for py := py0; py <= py1; py++ {
		for px := px0; px <= px1; px++ {
			fx, fy := float64(px)+0.5, float64(py)+0.5
			t := 0.0
			if l2 > 0 {
				t = math.Min(math.Max(((fx-x0)*dx+(fy-y0)*dy)/l2, 0), 1)
			}
			c.blend(px, py, col, w/2+0.5-math.Hypot(fx-x0-t*dx, fy-y0-t*dy))
		}
	}
}

func (c *canvas) frame(r image.Rectangle, col color.RGBA) {
	x0, y0, x1, y1 := float64(r.Min.X), float64(r.Min.Y), float64(r.Max.X-1), float64(r.Max.Y-1)
	for _, e := range [][4]float64{{x0, y0, x1, y0}, {x1, y0, x1, y1}, {x1, y1, x0, y1}, {x0, y1, x0, y0}} {
		c.line(e[0], e[1], e[2], e[3], 1, col)
	}
}

func (c *canvas) text(x, y, scale int, s string, col color.RGBA) {
	for _, ch := range []byte(strings.ToUpper(s)) {
		if rows, ok := glyphs[ch]; ok {
			for ry, bits := range rows {
				for rx := 0; rx < 5; rx++ {
					if bits>>(4-rx)&1 == 1 {
						c.fill(image.Rect(x+rx*scale, y+ry*scale, x+(rx+1)*scale, y+(ry+1)*scale).Intersect(c.clip), col)
					}
				}
			}
		}
		x += 6 * scale
	}
}

func num(v float64) string {
	if math.Abs(v) >= 100 {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

type scene struct {
	st      *moveStream
	rep     *SliceInspect
	by      string
	travels bool
	lo, hi  float64
	roles   [20]bool
	unit    string
	bed     [][2]float64
}

func newScene(st *moveStream, rep *SliceInspect, by string, travels bool, bed [][2]float64) *scene {
	sc := &scene{st: st, rep: rep, by: by, travels: travels, bed: bed}
	var vals []float64
	step := max(1, len(st.moves)/2000000)
	n := 0
	for _, l := range st.layers {
		for i := max(l.first, 1); i < l.end; i++ {
			m := st.moves[i]
			if m.typ != mvExtrude {
				continue
			}
			sc.roles[min(int(m.role), 19)] = true
			if n++; by != "feature" && by != "extruder" && n%step == 0 {
				vals = append(vals, sc.value(m, l.z))
			}
		}
	}
	if len(vals) > 0 {
		sort.Float64s(vals)
		sc.lo, sc.hi = vals[0], vals[int(0.995*float64(len(vals)-1))]
	}
	switch by {
	case "speed":
		sc.unit = "MM/S"
	case "flow":
		sc.unit = "MM3/S"
	case "z_delta":
		sc.unit, sc.lo, sc.hi = "MM", 0, math.Max(sc.hi, 0.05)
	}
	if sc.hi <= sc.lo {
		sc.hi = sc.lo + 1e-6
	}
	return sc
}

func (sc *scene) value(m move, z float32) float64 {
	switch sc.by {
	case "speed":
		return float64(m.feed)
	case "flow":
		return float64(m.mm3) * float64(m.feed)
	case "z_delta":
		return math.Abs(float64(z - m.z))
	}
	return 0
}

func (sc *scene) color(m move, z float32) color.RGBA {
	switch sc.by {
	case "extruder":
		return extruderPalette[int(m.ext)%len(extruderPalette)]
	case "speed", "flow", "z_delta":
		return ramp((sc.value(m, z) - sc.lo) / (sc.hi - sc.lo))
	}
	return rolePalette[min(int(m.role), 19)]
}

type projection func(x, y, z float64) (float64, float64)

type strokes struct {
	proj       projection
	scale      float64
	minW, maxW float64
}

func (sc *scene) draw(c *canvas, v strokes, layers []int, faint bool) {
	for _, li := range layers {
		l := sc.st.layers[li]
		for i := max(l.first, 1); i < l.end; i++ {
			m, p := sc.st.moves[i], sc.st.moves[i-1]
			if m.typ != mvExtrude && !(sc.travels && m.typ == mvTravel && !faint) {
				continue
			}
			x0, y0 := v.proj(float64(p.x), float64(p.y), float64(p.z))
			x1, y1 := v.proj(float64(m.x), float64(m.y), float64(m.z))
			if m.typ == mvTravel {
				c.line(x0, y0, x1, y1, 1, color.RGBA{150, 150, 150, 255})
				continue
			}
			col := faintColor
			if !faint {
				col = sc.color(m, l.z)
			}
			c.line(x0, y0, x1, y1, math.Min(math.Max(float64(m.width)*v.scale, v.minW), v.maxW), col)
		}
	}
}

func allLayers(sc *scene) []int {
	out := make([]int, len(sc.st.layers))
	for i := range out {
		out[i] = i
	}
	return out
}

func (sc *scene) rawBox(li int, brim bool) box {
	b := newBox()
	l := sc.st.layers[li]
	for i := max(l.first, 1); i < l.end; i++ {
		if m := sc.st.moves[i]; m.typ == mvExtrude && (isPart(m.role) || isSupport(m.role) || brim && m.role == roleBrim) {
			b.addMove(m, sc.st.moves[i-1])
		}
	}
	return b
}

func (sc *scene) layerBox(li int, brim bool) box {
	if b := sc.rawBox(li, brim); b.valid() {
		return b
	}
	return sc.fullBox()
}

func (sc *scene) fullBox() box {
	b := newBox()
	for li := range sc.st.layers {
		lb := sc.rawBox(li, true)
		if lb.valid() {
			b.add(lb.x0, lb.y0, lb.z0)
			b.add(lb.x1, lb.y1, lb.z1)
		}
	}
	return b
}

func unionBox(a, b box) box {
	for _, o := range []box{a, b} {
		if o.valid() {
			a.add(o.x0, o.y0, o.z0)
			a.add(o.x1, o.y1, o.z1)
		}
	}
	return a
}

func fit(r image.Rectangle, proj projection, pts [][3]float64) strokes {
	x0, y0, x1, y1 := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, p := range pts {
		x, y := proj(p[0], p[1], p[2])
		x0, y0, x1, y1 = math.Min(x0, x), math.Min(y0, y), math.Max(x1, x), math.Max(y1, y)
	}
	w, h := math.Max(x1-x0, 1e-6), math.Max(y1-y0, 1e-6)
	scale := math.Min(float64(r.Dx())/w, float64(r.Dy())/h)
	ox := float64(r.Min.X) + (float64(r.Dx())-w*scale)/2 - x0*scale
	oy := float64(r.Min.Y) + (float64(r.Dy())-h*scale)/2 - y0*scale
	return strokes{func(x, y, z float64) (float64, float64) {
		px, py := proj(x, y, z)
		return px*scale + ox, py*scale + oy
	}, scale, 1, 1}
}

func corners(b box) [][3]float64 {
	var out [][3]float64
	for _, x := range []float64{b.x0, b.x1} {
		for _, y := range []float64{b.y0, b.y1} {
			for _, z := range []float64{b.z0, b.z1} {
				out = append(out, [3]float64{x, y, z})
			}
		}
	}
	return out
}

func pad(b box, margin float64) box {
	b.x0, b.y0, b.x1, b.y1 = b.x0-margin, b.y0-margin, b.x1+margin, b.y1+margin
	return b
}

func inner(r image.Rectangle) image.Rectangle {
	return image.Rect(r.Min.X+10, r.Min.Y+26, r.Max.X-10, r.Max.Y-10)
}

func (sc *scene) panel(c *canvas, r image.Rectangle, title string) image.Rectangle {
	c.clip = c.img.Bounds()
	c.fill(r, paperColor)
	c.frame(r, gridColor)
	c.text(r.Min.X+10, r.Min.Y+9, 1, title, inkColor)
	area := inner(r)
	c.clip = r.Inset(1)
	return area
}

func (sc *scene) key(c *canvas, r image.Rectangle, legend bool) {
	c.clip = r.Inset(1)
	if legend && (sc.by == "feature" || sc.by == "extruder") {
		y := r.Min.Y + 28
		if sc.by == "extruder" {
			for id := range extruderPalette[:min(len(extruderPalette), 8)] {
				used := false
				for _, e := range sc.rep.Summary.Nozzles {
					used = used || e == id
				}
				if used {
					c.fill(image.Rect(r.Max.X-110, y, r.Max.X-102, y+8), extruderPalette[id])
					c.text(r.Max.X-96, y+1, 1, "EXTRUDER "+strconv.Itoa(id+1), inkColor)
					y += 13
				}
			}
			return
		}
		for role, used := range sc.roles {
			if used && role != roleNone && role != roleCustom {
				c.fill(image.Rect(r.Max.X-130, y, r.Max.X-122, y+8), rolePalette[role])
				c.text(r.Max.X-116, y+1, 1, roleNames[role], inkColor)
				y += 13
			}
		}
		return
	}
	if sc.unit == "" {
		return
	}
	x, y := r.Max.X-130, r.Max.Y-24
	for i := 0; i < 100; i++ {
		c.fill(image.Rect(x+i, y, x+i+1, y+7), ramp(float64(i)/99))
	}
	c.text(x, y+10, 1, num(sc.lo), inkColor)
	hi := num(sc.hi) + " " + sc.unit
	c.text(x+100-6*len(hi), y+10, 1, hi, inkColor)
}

func (sc *scene) scaleBar(c *canvas, r image.Rectangle, scale float64) {
	mm := math.Pow(10, math.Floor(math.Log10(float64(r.Dx())/scale*0.25)))
	for _, k := range []float64{5, 2, 1} {
		if mm*k*scale <= float64(r.Dx())*0.3 {
			mm *= k
			break
		}
	}
	x, y := float64(r.Min.X), float64(r.Max.Y-6)
	c.line(x, y, x+mm*scale, y, 1.5, inkColor)
	c.line(x, y-3, x, y+3, 1.5, inkColor)
	c.line(x+mm*scale, y-3, x+mm*scale, y+3, 1.5, inkColor)
	c.text(int(x), int(y)-14, 1, num(mm)+" MM", inkColor)
}

func (sc *scene) iso(c *canvas, r image.Rectangle, title string, world box, legend bool) {
	area := sc.panel(c, r, title)
	ca, sa, ce, se := math.Cos(math.Pi/4), math.Sin(math.Pi/4), math.Cos(math.Pi/6), math.Sin(math.Pi/6)
	proj := func(x, y, z float64) (float64, float64) {
		return x*ca - y*sa, -(z*ce + (x*sa+y*ca)*se)
	}
	pts := corners(world)
	for _, p := range sc.bed {
		pts = append(pts, [3]float64{p[0], p[1], 0})
	}
	v := fit(area, proj, pts)
	v.minW, v.maxW = 1, 1.6
	for i := range sc.bed {
		a, b := sc.bed[i], sc.bed[(i+1)%len(sc.bed)]
		x0, y0 := v.proj(a[0], a[1], 0)
		x1, y1 := v.proj(b[0], b[1], 0)
		c.line(x0, y0, x1, y1, 1, gridColor)
	}
	sc.draw(c, v, allLayers(sc), false)
	sc.key(c, r, legend)
}

func (sc *scene) side(c *canvas, r image.Rectangle, title string, world box) {
	area := sc.panel(c, r, title)
	world.y0, world.y1 = 0, 0
	world.z0 = 0
	v := fit(area, func(x, y, z float64) (float64, float64) { return x, -z }, corners(pad(world, 2)))
	v.minW, v.maxW = 1, 2
	x0, y0 := v.proj(world.x0-2, 0, 0)
	x1, _ := v.proj(world.x1+2, 0, 0)
	c.line(x0, y0, x1, y0, 1, gridColor)
	sc.draw(c, v, allLayers(sc), false)
	sc.scaleBar(c, area, v.scale)
}

func (sc *scene) top(c *canvas, r image.Rectangle, title string, li int, view box, mark *hotspot, legend bool) {
	area := sc.panel(c, r, title)
	v := fit(area, func(x, y, z float64) (float64, float64) { return x, -y }, corners(view))
	v.minW, v.maxW = 1, 12
	if li > 0 {
		sc.draw(c, v, []int{li - 1}, true)
	}
	sc.draw(c, v, []int{li}, false)
	if mark != nil {
		x0, y0 := v.proj(mark.BBox[0], mark.BBox[1], 0)
		x1, y1 := v.proj(mark.BBox[2], mark.BBox[3], 0)
		c.frame(image.Rect(int(math.Min(x0, x1))-3, int(math.Min(y0, y1))-3, int(math.Max(x0, x1))+4, int(math.Max(y0, y1))+4), flagColor)
	}
	sc.scaleBar(c, area, v.scale)
	sc.key(c, r, legend)
}

func (sc *scene) layerTitle(li int, extra string) string {
	l := sc.st.layers[li]
	return "LAYER " + strconv.Itoa(li+1) + " Z=" + num(float64(l.z)) + " MM" + extra
}

func (sc *scene) autoLayer() (int, *hotspot) {
	if len(sc.rep.Hotspots) > 0 {
		h := &sc.rep.Hotspots[0]
		return min(max(h.Layer-1, 0), len(sc.st.layers)-1), h
	}
	return len(sc.st.layers) / 2, nil
}

func hotspotView(h *hotspot) box {
	b := box{h.BBox[0], h.BBox[1], 0, h.BBox[2], h.BBox[3], 0}
	return pad(b, math.Max(5, 0.4*math.Max(b.x1-b.x0, b.y1-b.y0)))
}

func (sc *scene) title(label string) string {
	if label != "" {
		label += " "
	}
	return label + sc.rep.Summary.ID[:min(len(sc.rep.Summary.ID), 8)] + " " + num(sc.rep.Summary.TimeS) + "S " + num(sc.rep.Summary.FilamentG) + "G"
}

func bedPolygon(j *Job, fallback box) [][2]float64 {
	var out [][2]float64
	for _, pt := range strings.Split(gcodeConfig(j.OutputPath(j.Request.Output))["printable_area"], ",") {
		x, y, ok := strings.Cut(strings.TrimSpace(pt), "x")
		fx, ex := strconv.ParseFloat(x, 64)
		fy, ey := strconv.ParseFloat(y, 64)
		if ok && ex == nil && ey == nil {
			out = append(out, [2]float64{fx, fy})
		}
	}
	if len(out) >= 3 {
		return out
	}
	b := pad(fallback, 10)
	return [][2]float64{{b.x0, b.y0}, {b.x1, b.y0}, {b.x1, b.y1}, {b.x0, b.y1}}
}

func (sc *scene) world() box {
	b := sc.fullBox()
	b.z0 = 0
	return b
}

func (s *Server) loadScene(j *Job, by string, travels bool) (*scene, error) {
	rep, err := s.inspectJob(j)
	if err != nil {
		return nil, err
	}
	st, err := readMoveStream(movesFile(j))
	if err != nil {
		return nil, err
	}
	if len(st.layers) == 0 {
		return nil, errNoMoves
	}
	sc := newScene(st, rep, by, travels, nil)
	full := sc.fullBox()
	if !full.valid() {
		return nil, errNoMoves
	}
	sc.bed = bedPolygon(j, full)
	return sc, nil
}

type layerPick struct {
	layer  int
	view   *box
	mark   *hotspot
	picked bool
}

func (sc *scene) pick(q map[string][]string) (layerPick, string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	var p layerPick
	if zoom := get("zoom"); zoom != "" {
		idx, err := strconv.Atoi(strings.TrimPrefix(zoom, "hotspot:"))
		if !strings.HasPrefix(zoom, "hotspot:") || err != nil || idx < 0 || idx >= len(sc.rep.Hotspots) {
			return p, "zoom must be hotspot:N for a hotspot listed by inspect."
		}
		h := &sc.rep.Hotspots[idx]
		view := hotspotView(h)
		p = layerPick{layer: min(max(h.Layer-1, 0), len(sc.st.layers)-1), view: &view, mark: h, picked: true}
	}
	if raw := get("layer"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > len(sc.st.layers) {
			return p, "layer must be between 1 and " + strconv.Itoa(len(sc.st.layers)) + "."
		}
		p.layer, p.picked = n-1, true
		p.mark = nil
	} else if raw := get("z"); raw != "" {
		z, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(z) {
			return p, "z must be a number in mm."
		}
		best := math.Inf(1)
		for i, l := range sc.st.layers {
			if d := math.Abs(float64(l.z) - z); d < best {
				best, p.layer, p.picked = d, i, true
			}
		}
		p.mark = nil
	}
	if raw := get("bbox"); raw != "" {
		f := strings.Split(raw, ",")
		var v [4]float64
		for i := range v {
			if i >= len(f) {
				return p, "bbox must be x0,y0,x1,y1 in mm."
			}
			n, err := strconv.ParseFloat(strings.TrimSpace(f[i]), 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
				return p, "bbox must be x0,y0,x1,y1 in mm."
			}
			v[i] = n
		}
		view := box{math.Min(v[0], v[2]), math.Min(v[1], v[3]), 0, math.Max(v[0], v[2]), math.Max(v[1], v[3]), 0}
		if view.x1-view.x0 < 1 || view.y1-view.y0 < 1 {
			return p, "bbox width and height must be at least 1 mm."
		}
		p.view = &view
	}
	if !p.picked {
		var h *hotspot
		p.layer, h = sc.autoLayer()
		if p.mark == nil {
			p.mark = h
		}
	}
	return p, ""
}

func (sc *scene) layerView(p layerPick) box {
	if p.view != nil {
		return *p.view
	}
	return pad(sc.layerBox(p.layer, true), 3)
}

var renderSem = make(chan struct{}, 2)

func (s *Server) renderSlice(w http.ResponseWriter, r *http.Request) {
	select {
	case renderSem <- struct{}{}:
		defer func() { <-renderSem }()
	case <-r.Context().Done():
		return
	}
	j := s.job(w, r)
	if j == nil {
		return
	}
	q := r.URL.Query()
	by := q.Get("color_by")
	switch by {
	case "":
		by = "feature"
	case "feature", "speed", "flow", "extruder", "z_delta":
	default:
		fail(w, 400, "http_invalid", "color_by must be feature, speed, flow, extruder or z_delta.")
		return
	}
	mode := q.Get("mode")
	if mode != "" && mode != "sheet" && mode != "layer" {
		fail(w, 400, "http_invalid", "mode must be sheet or layer.")
		return
	}
	travels := q.Get("show_travels") == "1" || q.Get("show_travels") == "true"
	sc, err := s.loadScene(j, by, travels)
	if err != nil {
		failInspect(w, err)
		return
	}
	var other *scene
	if to := q.Get("compare_to"); to != "" {
		oj := s.otherJob(w, r, to)
		if oj == nil {
			return
		}
		if other, err = s.loadScene(oj, by, travels); err != nil {
			failInspect(w, err)
			return
		}
	}
	var c *canvas
	if mode == "layer" {
		p, bad := sc.pick(q)
		if bad != "" {
			fail(w, 400, "http_invalid", bad)
			return
		}
		if other != nil {
			c = newCanvas(1400, 740)
			view := sc.layerView(p)
			po := layerPick{layer: min(p.layer, len(other.st.layers)-1)}
			if p.view == nil {
				view = unionBox(view, other.layerView(po))
			}
			sc.top(c, image.Rect(10, 10, 700, 730), sc.layerTitle(p.layer, " "+sc.title("A")), p.layer, view, p.mark, true)
			other.top(c, image.Rect(700, 10, 1390, 730), other.layerTitle(po.layer, " "+other.title("B")), po.layer, view, nil, false)
		} else {
			c = newCanvas(1000, 800)
			sc.top(c, image.Rect(10, 10, 990, 790), sc.layerTitle(p.layer, " "+sc.title("")), p.layer, sc.layerView(p), p.mark, true)
		}
	} else if other != nil {
		c = newCanvas(1400, 740)
		world := unionBox(sc.world(), other.world())
		sc.iso(c, image.Rect(10, 10, 700, 730), sc.title("A"), world, true)
		other.iso(c, image.Rect(700, 10, 1390, 730), other.title("B"), world, false)
	} else {
		c = newCanvas(1200, 900)
		sc.iso(c, image.Rect(8, 8, 600, 450), "ISO "+sc.title(""), sc.world(), true)
		sc.side(c, image.Rect(600, 8, 1192, 450), "SIDE ELEVATION", sc.world())
		sc.top(c, image.Rect(8, 450, 600, 892), sc.layerTitle(0, ""), 0, pad(sc.layerBox(0, true), 3), nil, false)
		li, mark := sc.autoLayer()
		extra, view := "", pad(sc.layerBox(li, true), 3)
		if mark != nil {
			extra, view = " "+strings.ToUpper(mark.Kind), hotspotView(mark)
		}
		sc.top(c, image.Rect(600, 450, 1192, 892), sc.layerTitle(li, extra), li, view, mark, false)
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=60")
	_ = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(w, c.img)
}
