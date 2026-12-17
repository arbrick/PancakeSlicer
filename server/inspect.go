package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	mvTravel   = 8
	mvExtrude  = 10
	roleTop    = 6
	roleBridge = 9
	roleBrim   = 13
	roleCustom = 18
	roleNone   = 0
	roleOver   = 3
	maxMoves   = 1 << 26
)

var errNoMoves = errors.New("no move stream")

type move struct {
	x, y, z, feed, width, mm3, time, clearance float32
	typ, role, ext                             uint8
	state                                      uint32
}

type printLayer struct {
	first, end int
	z          float32
}

type moveStream struct {
	moves  []move
	layers []printLayer
	temps  []float32
	meta   struct {
		Statistics *struct {
			Grams      float64 `json:"total_weight_g"`
			MM         float64 `json:"total_used_filament_mm"`
			Toolchange int     `json:"total_toolchanges"`
		} `json:"statistics"`
		Times []struct {
			Time *float64 `json:"time"`
		} `json:"estimated_times"`
	}
}

func isPart(role uint8) bool    { return role >= 1 && role <= 11 }
func isSupport(role uint8) bool { return role >= 14 && role <= 16 }

func readMoveStream(path string) (*moveStream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errNoMoves
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	head := make([]byte, movesHeaderMin)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, fmt.Errorf("move stream header: %w", err)
	}
	if string(head[:8]) != "ORCAMV01" {
		return nil, errors.New("not a move stream")
	}
	le := binary.LittleEndian
	headerSize, stride, stateStride, layerStride := int(le.Uint32(head[8:])), int(le.Uint32(head[12:])), int(le.Uint32(head[16:])), int(le.Uint32(head[20:]))
	flags, count, states, layers, metaBytes := le.Uint32(head[28:]), le.Uint64(head[32:]), int(le.Uint32(head[40:])), int(le.Uint32(head[44:])), le.Uint64(head[48:])
	if headerSize < movesHeaderMin || stride < plainMoveStride || stateStride < 32 || layerStride < 16 || count > maxMoves || metaBytes > 1<<26 {
		return nil, errors.New("unsupported move stream layout")
	}
	if _, err := r.Discard(headerSize - movesHeaderMin); err != nil {
		return nil, err
	}
	st := &moveStream{moves: make([]move, 0, count), temps: make([]float32, 0, states)}
	buf := make([]byte, max(stride, stateStride, layerStride))
	for i := 0; i < states; i++ {
		if _, err := io.ReadFull(r, buf[:stateStride]); err != nil {
			return nil, fmt.Errorf("move stream states: %w", err)
		}
		st.temps = append(st.temps, math.Float32frombits(le.Uint32(buf[4:])))
	}
	f32 := func(o int) float32 { return math.Float32frombits(le.Uint32(buf[o:])) }
	nan := float32(math.NaN())
	for i := uint64(0); i < count; i++ {
		if _, err := io.ReadFull(r, buf[:stride]); err != nil {
			return nil, fmt.Errorf("move stream moves: %w", err)
		}
		m := move{typ: buf[4] & 0x7f, role: buf[5], ext: buf[6], x: f32(8), y: f32(12), z: f32(16), feed: f32(24), width: f32(28), mm3: f32(36), time: f32(40), state: le.Uint32(buf[48:]), clearance: nan}
		if flags&1 != 0 && stride >= extMoveStride {
			m.clearance = f32(56)
		}
		st.moves = append(st.moves, m)
	}
	type tableRow struct {
		first int
		z     float32
	}
	table := make([]tableRow, 0, layers)
	for i := 0; i < layers; i++ {
		if _, err := io.ReadFull(r, buf[:layerStride]); err != nil {
			return nil, fmt.Errorf("move stream layers: %w", err)
		}
		table = append(table, tableRow{int(min(le.Uint64(buf[4:]), uint64(len(st.moves)))), f32(12)})
	}
	if metaBytes > 0 {
		raw := make([]byte, metaBytes)
		if _, err := io.ReadFull(r, raw); err == nil {
			_ = json.Unmarshal(raw, &st.meta)
		}
	}
	for k, row := range table {
		end := len(st.moves)
		if k+1 < len(table) {
			end = table[k+1].first
		}
		z, printed := row.z, false
		top := float32(0)
		for i := row.first; i < end; i++ {
			if m := st.moves[i]; m.typ == mvExtrude && m.role != roleCustom && m.role != roleNone {
				printed = true
				top = max(top, m.z)
			}
		}
		if !printed || end <= row.first {
			continue
		}
		if z <= 0 {
			z = top
		}
		st.layers = append(st.layers, printLayer{row.first, end, z})
	}
	return st, nil
}

type box struct{ x0, y0, z0, x1, y1, z1 float64 }

func newBox() box {
	inf := math.Inf(1)
	return box{inf, inf, inf, -inf, -inf, -inf}
}

func (b *box) add(x, y, z float64) {
	b.x0, b.y0, b.z0 = min(b.x0, x), min(b.y0, y), min(b.z0, z)
	b.x1, b.y1, b.z1 = max(b.x1, x), max(b.y1, y), max(b.z1, z)
}

func (b *box) addMove(m, p move) {
	h := float64(m.width) / 2
	b.add(float64(m.x)-h, float64(m.y)-h, float64(m.z))
	b.add(float64(m.x)+h, float64(m.y)+h, float64(m.z))
	b.add(float64(p.x), float64(p.y), float64(p.z))
}

func (b box) valid() bool { return b.x1 >= b.x0 }

func r2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

func rnd(v float64) *float64 {
	v = r2(v)
	return &v
}

type bounds struct {
	Min  [3]float64 `json:"min"`
	Max  [3]float64 `json:"max"`
	Size [3]float64 `json:"size"`
}

func (b box) bounds() *bounds {
	if !b.valid() {
		return nil
	}
	out := &bounds{Min: [3]float64{r2(b.x0), r2(b.y0), r2(b.z0)}, Max: [3]float64{r2(b.x1), r2(b.y1), r2(b.z1)}}
	out.Size = [3]float64{r2(b.x1 - b.x0), r2(b.y1 - b.y0), r2(b.z1 - b.z0)}
	return out
}

type hotspot struct {
	Kind     string     `json:"kind"`
	Layer    int        `json:"layer"`
	Z        float64    `json:"z_mm"`
	BBox     [4]float64 `json:"bbox_xy"`
	Area     float64    `json:"area_mm2"`
	Span     float64    `json:"span_mm"`
	Severity string     `json:"severity"`
}

func newHotspot(kind string, layer int, z float64, b box, area, span float64, severity string) hotspot {
	return hotspot{kind, layer, r2(z), [4]float64{r2(b.x0), r2(b.y0), r2(b.x1), r2(b.y1)}, r2(area), r2(span), severity}
}

func grade(v, med, high float64) string {
	switch {
	case v >= high:
		return "high"
	case v >= med:
		return "medium"
	}
	return "low"
}

type grid struct {
	x0, y0, cell    float64
	nx, ny          int
	cur, prev       []uint8
	curIdx, prevIdx []int32
}

func newGrid(b box) *grid {
	g := &grid{x0: b.x0 - 2, y0: b.y0 - 2, cell: 0.5}
	w, h := b.x1-b.x0+4, b.y1-b.y0+4
	if n := w * h / (g.cell * g.cell); n > 1<<22 {
		g.cell *= math.Sqrt(n / (1 << 22))
	}
	g.nx, g.ny = int(w/g.cell)+2, int(h/g.cell)+2
	g.cur, g.prev = make([]uint8, g.nx*g.ny), make([]uint8, g.nx*g.ny)
	return g
}

func (g *grid) at(x, y float64) (int, int) {
	return min(max(int((x-g.x0)/g.cell), 1), g.nx-2), min(max(int((y-g.y0)/g.cell), 1), g.ny-2)
}

func (g *grid) stamp(cx, cy int, bit uint8) {
	i := cy*g.nx + cx
	if g.cur[i] == 0 {
		g.curIdx = append(g.curIdx, int32(i))
	}
	g.cur[i] |= bit
}

func (g *grid) supported(cx, cy int) bool {
	for dy := -1; dy <= 1; dy++ {
		for dx := -1; dx <= 1; dx++ {
			if g.prev[(cy+dy)*g.nx+cx+dx]&3 != 0 {
				return true
			}
		}
	}
	return false
}

func (g *grid) advance() {
	for _, i := range g.prevIdx {
		g.prev[i] = 0
	}
	g.prev, g.cur = g.cur, g.prev
	g.prevIdx, g.curIdx = g.curIdx, g.prevIdx[:0]
}

type brimSeg struct{ x, y, area float64 }

func (a *analysis) firstLayer(g *grid, flat box, brim []brimSeg) {
	if flat.valid() {
		a.ratio = (a.part.z1 - a.part.z0) / math.Max(math.Min(flat.x1-flat.x0, flat.y1-flat.y0), 0.1)
	}
	if len(brim) == 0 {
		return
	}
	outside := make([]bool, len(g.cur))
	queue := []int32{0}
	outside[0] = true
	for len(queue) > 0 {
		i := int(queue[len(queue)-1])
		queue = queue[:len(queue)-1]
		x, y := i%g.nx, i/g.nx
		for _, n := range [4][2]int{{x - 1, y}, {x + 1, y}, {x, y - 1}, {x, y + 1}} {
			if n[0] < 0 || n[1] < 0 || n[0] >= g.nx || n[1] >= g.ny {
				continue
			}
			if j := n[1]*g.nx + n[0]; !outside[j] && g.cur[j]&1 == 0 {
				outside[j] = true
				queue = append(queue, int32(j))
			}
		}
	}
	for _, s := range brim {
		cx, cy := g.at(s.x, s.y)
		if i := cy*g.nx + cx; !outside[i] && g.cur[i]&1 == 0 {
			a.brimHoles += s.area
		}
	}
}

func (a *analysis) floatingIslands(g *grid, layer int, z float64) []hotspot {
	var out []hotspot
	var stack []int32
	for _, start := range g.curIdx {
		if g.cur[start]&5 != 1 {
			continue
		}
		g.cur[start] |= 4
		stack = append(stack[:0], start)
		cells, held, b := 0, false, newBox()
		for len(stack) > 0 {
			i := int(stack[len(stack)-1])
			stack = stack[:len(stack)-1]
			x, y := i%g.nx, i/g.nx
			cells++
			b.add(g.x0+float64(x)*g.cell, g.y0+float64(y)*g.cell, z)
			if !held && x > 0 && y > 0 && x < g.nx-1 && y < g.ny-1 && g.supported(x, y) {
				held = true
			}
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					if x+dx < 0 || y+dy < 0 || x+dx >= g.nx || y+dy >= g.ny {
						continue
					}
					if j := (y+dy)*g.nx + x + dx; g.cur[j]&5 == 1 {
						g.cur[j] |= 4
						stack = append(stack, int32(j))
					}
				}
			}
		}
		if area := float64(cells) * g.cell * g.cell; !held && area >= 1 {
			out = append(out, newHotspot("floating_island", layer, z, b, area, math.Max(b.x1-b.x0, b.y1-b.y0), grade(area, 5, 25)))
		}
	}
	return out
}

func (a *analysis) scanTops(st *moveStream) {
	var ranges []float64
	runLen, lo, hi := 0, float32(0), float32(0)
	flush := func() {
		if runLen >= 2 {
			ranges = append(ranges, float64(hi-lo))
		}
		runLen = 0
	}
	for i := 1; i < len(st.moves); i++ {
		m := st.moves[i]
		if m.typ != mvExtrude || m.role != roleTop {
			flush()
			continue
		}
		if runLen == 0 {
			lo, hi = m.z, m.z
		}
		lo, hi = min(lo, m.z), max(hi, m.z)
		runLen++
	}
	flush()
	sort.Float64s(ranges)
	a.topRuns = len(ranges)
	for _, v := range ranges {
		if v > 0.02 {
			a.topVarying++
		}
	}
	if n := len(ranges); n > 0 {
		a.p50, a.p90 = ranges[(n-1)/2], ranges[(n-1)*9/10]
	}
}

type analysis struct {
	part, withBrim                               box
	nozzles                                      []int
	maxFlow, minLayerTime, minLayerZ             float64
	minLayer                                     int
	contact, brim, brimHoles, ratio, layerHeight float64
	hotspots                                     []hotspot
	topRuns, topVarying                          int
	p50, p90                                     float64
	minClearance                                 float64
	firstTemp, lastTemp                          float32
}

func analyze(st *moveStream) *analysis {
	a := &analysis{part: newBox(), withBrim: newBox(), minLayerTime: math.Inf(1), minClearance: math.NaN()}
	all := newBox()
	used := map[int]bool{}
	for i := 1; i < len(st.moves); i++ {
		m, p := st.moves[i], st.moves[i-1]
		if m.typ != mvExtrude || m.role == roleCustom || m.role == roleNone {
			continue
		}
		if isPart(m.role) || isSupport(m.role) {
			all.addMove(m, p)
		}
		if isPart(m.role) {
			a.part.addMove(m, p)
			a.withBrim.addMove(m, p)
		} else if m.role == roleBrim {
			a.withBrim.addMove(m, p)
		}
		used[int(m.ext)] = true
		a.maxFlow = max(a.maxFlow, float64(m.mm3)*float64(m.feed))
		if c := float64(m.clearance); !math.IsNaN(c) && (math.IsNaN(a.minClearance) || c < a.minClearance) {
			a.minClearance = c
		}
		if a.firstTemp == 0 && int(m.state) < len(st.temps) {
			a.firstTemp = st.temps[m.state]
		}
		if int(m.state) < len(st.temps) {
			a.lastTemp = st.temps[m.state]
		}
	}
	for id := range used {
		a.nozzles = append(a.nozzles, id)
	}
	sort.Ints(a.nozzles)
	steps := make([]float64, 0, len(st.layers))
	for k := 1; k < len(st.layers); k++ {
		if d := float64(st.layers[k].z - st.layers[k-1].z); d > 0.001 {
			steps = append(steps, d)
		}
	}
	if len(steps) > 0 {
		sort.Float64s(steps)
		a.layerHeight = steps[len(steps)/2]
	}
	for k, l := range st.layers {
		t := 0.0
		for i := l.first; i < l.end; i++ {
			t += float64(st.moves[i].time)
		}
		if t < a.minLayerTime {
			a.minLayerTime, a.minLayer, a.minLayerZ = t, k+1, float64(l.z)
		}
	}
	if !all.valid() {
		return a
	}
	a.scanLayers(st, newGrid(all))
	a.scanTops(st)
	return a
}

type overhangBand struct {
	layer int
	z     float64
	b     box
	area  float64
}

func (a *analysis) scanLayers(st *moveStream, g *grid) {
	bands := map[int]*overhangBand{}
	var islands, bridges []hotspot
	flat := newBox()
	for li, l := range st.layers {
		z := float64(l.z)
		bridge, bridgeArea, bridgeMax := newBox(), 0.0, 0.0
		var brimSegs []brimSeg
		for i := max(l.first, 1); i < l.end; i++ {
			m, p := st.moves[i], st.moves[i-1]
			if m.typ != mvExtrude || m.role == roleCustom || m.role == roleNone {
				continue
			}
			dx, dy, dz := float64(m.x-p.x), float64(m.y-p.y), float64(m.z-p.z)
			length := math.Sqrt(dx*dx + dy*dy + dz*dz)
			area := length * float64(m.width)
			if li == 0 {
				if isPart(m.role) {
					a.contact += area
					flat.addMove(m, p)
				} else if m.role == roleBrim {
					a.brim += area
					brimSegs = append(brimSegs, brimSeg{float64(m.x+p.x) / 2, float64(m.y+p.y) / 2, area})
				}
			}
			if m.role == roleBridge {
				bridge.addMove(m, p)
				bridgeArea += area
				bridgeMax = max(bridgeMax, length)
			}
			bit := uint8(0)
			switch {
			case isPart(m.role):
				bit = 1
			case isSupport(m.role):
				bit = 2
			}
			if bit == 0 {
				continue
			}
			n := int(math.Hypot(dx, dy)/(g.cell*0.5)) + 1
			unsupported := 0
			for k := 0; k <= n; k++ {
				t := float64(k) / float64(n)
				cx, cy := g.at(float64(p.x)+dx*t, float64(p.y)+dy*t)
				g.stamp(cx, cy, bit)
				if m.role == roleOver && li > 0 && !g.supported(cx, cy) {
					unsupported++
				}
			}
			if m.role == roleOver && li > 0 && unsupported*2 >= n+1 {
				key := int(z / 5)
				band := bands[key]
				if band == nil {
					band = &overhangBand{layer: li + 1, z: z, b: newBox()}
					bands[key] = band
				}
				band.area += area
				band.b.addMove(m, p)
			}
		}
		if li == 0 {
			a.firstLayer(g, flat, brimSegs)
		} else {
			islands = append(islands, a.floatingIslands(g, li+1, z)...)
		}
		if bridgeMax >= 10 && bridge.valid() {
			bridges = append(bridges, newHotspot("long_bridge", li+1, z, bridge, bridgeArea, bridgeMax, grade(bridgeMax, 20, 40)))
		}
		g.advance()
	}
	for _, band := range bands {
		if band.area >= 4 {
			a.hotspots = append(a.hotspots, newHotspot("unsupported_overhang", band.layer, band.z, band.b, band.area, math.Max(band.b.x1-band.b.x0, band.b.y1-band.b.y0), grade(band.area, 40, 200)))
		}
	}
	a.hotspots = append(a.hotspots, islands...)
	a.hotspots = append(a.hotspots, bridges...)
}

type tempPair struct {
	Initial  *float64 `json:"initial"`
	Printing *float64 `json:"printing"`
}

type inspectSummary struct {
	ID          string   `json:"id"`
	State       JobState `json:"state"`
	TimeS       float64  `json:"time_s"`
	FilamentG   float64  `json:"filament_g"`
	FilamentMM  float64  `json:"filament_mm"`
	Layers      int      `json:"layer_count"`
	LayerHeight float64  `json:"layer_height_mm"`
	BBoxPart    *bounds  `json:"bbox_part_mm"`
	BBoxBrim    *bounds  `json:"bbox_with_brim_mm"`
	Nozzles     []int    `json:"nozzles_used"`
	Toolchanges int      `json:"toolchanges"`
}

type inspectEnvelope struct {
	Temps struct {
		Nozzle  tempPair `json:"nozzle"`
		Bed     tempPair `json:"bed"`
		Chamber tempPair `json:"chamber"`
	} `json:"temps"`
	MaxFlow      float64 `json:"max_volumetric_flow_mm3_s"`
	MinLayerTime float64 `json:"min_layer_time_s"`
	MinLayer     int     `json:"min_layer_time_layer"`
	MinLayerZ    float64 `json:"min_layer_time_z_mm"`
}

type inspectAdhesion struct {
	Contact   float64 `json:"first_layer_contact_mm2"`
	Brim      float64 `json:"brim_area_mm2"`
	Ratio     float64 `json:"height_to_min_footprint_ratio"`
	BrimHoles float64 `json:"brim_inside_holes"`
}

type inspectNonplanar struct {
	Method    string   `json:"method"`
	Curved    *float64 `json:"curved_top_area_mm2"`
	Flat      *float64 `json:"flat_top_area_mm2"`
	VaryPct   float64  `json:"pct_top_paths_z_var_gt_0_02mm"`
	P50       float64  `json:"z_range_p50_mm"`
	P90       float64  `json:"z_range_p90_mm"`
	Clearance *float64 `json:"min_clearance_mm"`
	Hits      int      `json:"hit_moves"`
	Grazes    int      `json:"graze_moves"`
}

type SliceInspect struct {
	Summary      inspectSummary   `json:"summary"`
	Envelope     inspectEnvelope  `json:"envelope"`
	Adhesion     inspectAdhesion  `json:"adhesion"`
	HotspotCount int              `json:"hotspot_count"`
	Hotspots     []hotspot        `json:"hotspots"`
	Nonplanar    inspectNonplanar `json:"nonplanar"`
	Warnings     []string         `json:"warnings"`
}

type inspectRecord struct {
	Statistics *struct {
		Grams      float64 `json:"total_weight_g"`
		MM         float64 `json:"total_used_filament_mm"`
		Toolchange int     `json:"total_toolchanges"`
	} `json:"statistics"`
	Text   map[string]any `json:"text_summary"`
	Inputs struct {
		Mode string `json:"mode"`
	} `json:"inputs"`
	Totals struct {
		Verifier struct {
			Min *float64 `json:"min_clearance_mm"`
		} `json:"verifier"`
	} `json:"totals"`
	Report struct {
		Clearance struct {
			Hits   int `json:"hits"`
			Grazes int `json:"cone_graze_moves"`
		} `json:"clearance"`
		Objects []struct {
			Curved   float64  `json:"curved_top_mm2"`
			Flat     float64  `json:"flat_top_mm2"`
			Warnings []string `json:"warnings"`
		} `json:"objects"`
	} `json:"nonplanar_report"`
	Warnings []string `json:"object_warnings"`
}

func recordNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

func gcodeConfig(path string) map[string]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	tail := min(st.Size(), 1<<20)
	buf := make([]byte, tail)
	if _, err := f.ReadAt(buf, st.Size()-tail); err != nil && err != io.EOF {
		return nil
	}
	config := map[string]string{}
	for _, line := range bytes.Split(buf, []byte("\n")) {
		if key, value, ok := strings.Cut(strings.TrimSpace(string(line)), " = "); ok && strings.HasPrefix(key, "; ") {
			config[key[2:]] = strings.TrimSpace(value)
		}
	}
	return config
}

func configNumber(config map[string]string, key string, index int) *float64 {
	parts := strings.Split(config[key], ",")
	if index >= len(parts) {
		index = 0
	}
	if config[key] == "" {
		return nil
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(parts[index]), 64); err == nil && v > 0 {
		return rnd(v)
	}
	return nil
}

var bedKeys = map[string]string{"Cool Plate": "cool_plate_temp", "Engineering Plate": "eng_plate_temp", "Smooth PEI Plate / High Temp Plate": "hot_plate_temp", "Textured PEI Plate": "textured_plate_temp", "Textured Cool Plate": "textured_cool_plate_temp", "Supertack Plate": "supertack_plate_temp"}

var inspectCache struct {
	sync.Mutex
	items map[string]*SliceInspect
}

func movesFile(j *Job) string {
	if _, err := os.Stat(j.ExtendedMovesPath()); err == nil {
		return j.ExtendedMovesPath()
	}
	return j.MovesPath()
}

func (s *Server) inspectJob(j *Job) (*SliceInspect, error) {
	if !j.Previewable() {
		return nil, errNoMoves
	}
	path := movesFile(j)
	info, err := os.Stat(path)
	if err != nil {
		return nil, errNoMoves
	}
	key := fmt.Sprintf("%s|%d|%d|%s", j.ID, info.Size(), info.ModTime().UnixNano(), j.State())
	inspectCache.Lock()
	cached := inspectCache.items[key]
	inspectCache.Unlock()
	if cached != nil {
		return cached, nil
	}
	st, err := readMoveStream(path)
	if err != nil {
		return nil, err
	}
	report := buildInspect(j, st, analyze(st))
	inspectCache.Lock()
	if len(inspectCache.items) >= 16 || inspectCache.items == nil {
		inspectCache.items = map[string]*SliceInspect{}
	}
	inspectCache.items[key] = report
	inspectCache.Unlock()
	return report, nil
}

func buildInspect(j *Job, st *moveStream, a *analysis) *SliceInspect {
	var rec inspectRecord
	_ = json.Unmarshal(j.Record(), &rec)
	out := &SliceInspect{Hotspots: []hotspot{}, Warnings: []string{}}
	sum := &out.Summary
	sum.ID, sum.State = j.ID, j.State()
	sum.Layers, sum.LayerHeight = len(st.layers), r2(a.layerHeight)
	sum.BBoxPart, sum.BBoxBrim = a.part.bounds(), a.withBrim.bounds()
	sum.Nozzles = append([]int{}, a.nozzles...)
	stats := rec.Statistics
	if stats == nil {
		stats = st.meta.Statistics
	}
	if stats != nil {
		sum.FilamentG, sum.FilamentMM, sum.Toolchanges = r2(stats.Grams), r2(stats.MM), stats.Toolchange
	}
	if t, ok := recordNumber(rec.Text["estimated_time_s"]); ok {
		sum.TimeS = r2(t)
	} else if len(st.meta.Times) > 0 && st.meta.Times[0].Time != nil {
		sum.TimeS = r2(*st.meta.Times[0].Time)
	} else {
		for _, m := range st.moves {
			sum.TimeS += float64(m.time)
		}
		sum.TimeS = r2(sum.TimeS)
	}
	env := &out.Envelope
	env.MaxFlow, env.MinLayer, env.MinLayerZ = r2(a.maxFlow), a.minLayer, r2(a.minLayerZ)
	if !math.IsInf(a.minLayerTime, 1) {
		env.MinLayerTime = r2(a.minLayerTime)
	}
	config := gcodeConfig(j.OutputPath(j.Request.Output))
	if sum.LayerHeight == 0 {
		if v := configNumber(config, "layer_height", 0); v != nil {
			sum.LayerHeight = *v
		}
	}
	slot := 0
	if len(a.nozzles) > 0 {
		slot = a.nozzles[0]
	}
	bed := bedKeys[config["curr_bed_type"]]
	if bed == "" {
		bed = "hot_plate_temp"
	}
	env.Temps.Nozzle = tempPair{configNumber(config, "nozzle_temperature_initial_layer", slot), configNumber(config, "nozzle_temperature", slot)}
	env.Temps.Bed = tempPair{configNumber(config, bed+"_initial_layer", slot), configNumber(config, bed, slot)}
	chamber := configNumber(config, "chamber_temperature", slot)
	env.Temps.Chamber = tempPair{chamber, chamber}
	if env.Temps.Nozzle.Printing == nil && a.lastTemp > 0 {
		env.Temps.Nozzle = tempPair{rnd(float64(a.firstTemp)), rnd(float64(a.lastTemp))}
	}
	out.Adhesion = inspectAdhesion{r2(a.contact), r2(a.brim), r2(a.ratio), r2(a.brimHoles)}
	rank := map[string]int{"high": 0, "medium": 1, "low": 2}
	kinds := map[string]int{"floating_island": 0, "unsupported_overhang": 1, "long_bridge": 2}
	sort.SliceStable(a.hotspots, func(i, k int) bool {
		x, y := a.hotspots[i], a.hotspots[k]
		if rank[x.Severity] != rank[y.Severity] {
			return rank[x.Severity] < rank[y.Severity]
		}
		if kinds[x.Kind] != kinds[y.Kind] {
			return kinds[x.Kind] < kinds[y.Kind]
		}
		return x.Area > y.Area
	})
	out.HotspotCount = len(a.hotspots)
	perKind := map[string]int{}
	for _, h := range a.hotspots {
		if perKind[h.Kind]++; perKind[h.Kind] <= 5 {
			out.Hotspots = append(out.Hotspots, h)
		}
	}
	np := &out.Nonplanar
	np.Method = rec.Inputs.Mode
	if np.Method == "" {
		np.Method = "off"
	}
	if len(rec.Report.Objects) > 0 {
		var curved, flat float64
		for _, o := range rec.Report.Objects {
			curved += o.Curved
			flat += o.Flat
		}
		np.Curved, np.Flat = rnd(curved), rnd(flat)
	}
	if a.topRuns > 0 {
		np.VaryPct = r2(100 * float64(a.topVarying) / float64(a.topRuns))
	}
	np.P50, np.P90 = r2(a.p50), r2(a.p90)
	switch {
	case rec.Totals.Verifier.Min != nil:
		np.Clearance = rnd(*rec.Totals.Verifier.Min)
	case !math.IsNaN(a.minClearance):
		np.Clearance = rnd(a.minClearance)
	}
	np.Hits, np.Grazes = rec.Report.Clearance.Hits, rec.Report.Clearance.Grazes
	seen := map[string]bool{}
	warnings := rec.Warnings
	for _, o := range rec.Report.Objects {
		warnings = append(warnings, o.Warnings...)
	}
	for _, w := range warnings {
		if len(out.Warnings) < 10 && !seen[w] {
			seen[w] = true
			out.Warnings = append(out.Warnings, w[:min(len(w), 240)])
		}
	}
	return out
}

func (s *Server) inspectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/jobs/{id}/inspect", s.inspectSlice)
	mux.HandleFunc("GET /api/jobs/{id}/compare", s.compareSlices)
	mux.HandleFunc("GET /api/jobs/{id}/render", s.renderSlice)
}

func failInspect(w http.ResponseWriter, err error) {
	if errors.Is(err, errNoMoves) {
		fail(w, 404, "toolpath_preview_data_isnt")
		return
	}
	fail(w, 500, "http_internal", err.Error())
}

func (s *Server) inspectSlice(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	report, err := s.inspectJob(j)
	if err != nil {
		failInspect(w, err)
		return
	}
	writeJSON(w, 200, report)
}

func (s *Server) otherJob(w http.ResponseWriter, r *http.Request, id string) *Job {
	j := s.jobs.Get(id)
	if j == nil || !s.ownsJob(r, j) {
		fail(w, 404, "couldnt_find_slice_job")
		return nil
	}
	return j
}

type delta struct {
	A     *float64 `json:"a"`
	B     *float64 `json:"b"`
	Delta *float64 `json:"delta"`
}

func pair(a, b *float64) delta {
	d := delta{A: a, B: b}
	if a != nil && b != nil {
		d.Delta = rnd(*b - *a)
	}
	return d
}

func val(v float64) *float64 { return rnd(v) }

type SliceCompare struct {
	A      string           `json:"a"`
	B      string           `json:"b"`
	Deltas map[string]delta `json:"deltas"`
}

func (s *Server) compareSlices(w http.ResponseWriter, r *http.Request) {
	j := s.job(w, r)
	if j == nil {
		return
	}
	to := r.URL.Query().Get("to")
	if to == "" {
		fail(w, 400, "http_invalid", "Pass to=<slice id> to compare against.")
		return
	}
	other := s.otherJob(w, r, to)
	if other == nil {
		return
	}
	a, err := s.inspectJob(j)
	if err != nil {
		failInspect(w, err)
		return
	}
	b, err := s.inspectJob(other)
	if err != nil {
		failInspect(w, err)
		return
	}
	writeJSON(w, 200, SliceCompare{A: j.ID, B: other.ID, Deltas: map[string]delta{
		"time_s":              pair(val(a.Summary.TimeS), val(b.Summary.TimeS)),
		"filament_g":          pair(val(a.Summary.FilamentG), val(b.Summary.FilamentG)),
		"layer_count":         pair(val(float64(a.Summary.Layers)), val(float64(b.Summary.Layers))),
		"max_flow":            pair(val(a.Envelope.MaxFlow), val(b.Envelope.MaxFlow)),
		"hotspot_count":       pair(val(float64(a.HotspotCount)), val(float64(b.HotspotCount))),
		"curved_top_area_mm2": pair(a.Nonplanar.Curved, b.Nonplanar.Curved),
		"min_clearance_mm":    pair(a.Nonplanar.Clearance, b.Nonplanar.Clearance),
	}})
}
