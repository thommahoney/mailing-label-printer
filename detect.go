package main

import (
	"image"
	"math"
	"slices"
)

// detection is the best guess at where the label is on a page.
type detection struct {
	Rect    image.Rectangle // in source pixels
	Score   float64
	Barcode bool
	page    int
	points  [4]float64 // x, y, w, h in PDF points; set by the PDF path
}

// findLabel locates the mailing label. ppi is the source resolution, or 0 if
// unknown. It returns false only for a blank page.
//
// It groups ink into clusters at a series of increasing gap sizes, which yields
// every plausible block on the page, then scores each on what makes a shipping
// label a shipping label: it holds the barcodes, is about 4x6, is set apart
// from its surroundings, and often has a printed border.
func findLabel(src *image.Gray, ppi float64) (detection, bool) {
	g := newInkGrid(src)
	whole, ok := g.content()
	if !ok {
		return detection{}, false
	}
	// Images rarely carry a trustworthy resolution, but something shaped like a
	// Letter page almost certainly is one.
	sw, sh := float64(src.Rect.Dx()), float64(src.Rect.Dy())
	if ppi == 0 && math.Abs(math.Max(sw, sh)/math.Min(sw, sh)-11/8.5) < 0.015 {
		ppi = math.Max(sw, sh) / 11
	}
	cells := math.Max(float64(g.w), float64(g.h)) / 11 // grid cells per inch
	if ppi > 0 {
		cells = ppi / float64(g.step)
	}

	reach := 3.5 * cells
	if ppi == 0 {
		reach = 0.6 * float64(max(g.w, g.h)) // the label may be the whole image
	}
	g.linkRules(cells, int(reach))

	bars := g.barcodes(src)
	totalBars := sumBars(bars, image.Rect(0, 0, g.w, g.h))
	finish := func(r image.Rectangle, score float64) (detection, bool) {
		px := image.Rect(r.Min.X*g.step, r.Min.Y*g.step, r.Max.X*g.step, r.Max.Y*g.step)
		return detection{Rect: px.Intersect(src.Rect), Score: score, Barcode: sumBars(bars, r) > 0}, true
	}

	// A page that is itself label sized has nothing on it but the label.
	if ppi > 0 && math.Min(sw, sh)/ppi <= 5 && math.Max(sw, sh)/ppi <= 8.5 {
		return finish(whole, 1)
	}

	score := func(r image.Rectangle, separation float64) float64 {
		w, h := float64(r.Dx()), float64(r.Dy())
		long, short := math.Max(w, h), math.Min(w, h)
		s := aspectScore(long / short)
		if ppi > 0 {
			s *= falloff(short/cells, 2.8, 5.6, 0.3) * falloff(long/cells, 4.2, 8.2, 0.3)
		} else {
			s *= falloff(w*h/float64(g.w*g.h), 0.2, 1, 0.7)
		}
		if totalBars > 0 {
			in := float64(sumBars(bars, r)) / float64(totalBars)
			if in == 0 {
				s *= 0.1
			} else {
				s *= 0.4 + 0.6*in
			}
		}
		if g.framed(r) {
			s *= 1.3 // a border settles it, however close the neighbours are
		} else {
			s *= 0.7 + 0.3*math.Min(1, separation/(0.15*cells))
		}
		return s
	}

	best, bestScore := whole, score(whole, math.Inf(1))
	consider := func(r image.Rectangle, separation, weight float64) {
		if s := weight * score(r, separation); s > bestScore {
			best, bestScore = r, s
		}
	}
	for _, c := range append(g.clusters(g.ink, cells), g.clusters(g.linked, cells)...) {
		consider(c.rect, c.separation, 1)
		// Text sitting closer to the label than the label's own inner gaps
		// can't be split off by clustering, so also try peeling off edge rows.
		if c.rect.Dx()*c.rect.Dy() > g.w*g.h/8 {
			for _, p := range g.peeled(c.rect, bars) {
				consider(p.rect, p.separation, 0.85)
			}
		}
	}
	return finish(best, bestScore)
}

// aspectScore is 1 for the shapes labels come in and falls off either side.
func aspectScore(a float64) float64 { return falloff(a, 1.38, 1.62, 0.25) }

// falloff is 1 between lo and hi and decays with log distance outside.
func falloff(v, lo, hi, width float64) float64 {
	if v <= 0 {
		return 0
	}
	d := 0.0
	if v < lo {
		d = math.Log(lo / v)
	} else if v > hi {
		d = math.Log(v / hi)
	}
	return math.Exp(-(d / width) * (d / width))
}

// inkGrid is a reduced map of which parts of the page have ink.
type inkGrid struct {
	w, h, step int
	threshold  uint8
	ink        []bool
	linked     []bool // ink plus the lines added by linkRules
}

func newInkGrid(src *image.Gray) *inkGrid {
	W, H := src.Rect.Dx(), src.Rect.Dy()
	step := max(1, int(math.Ceil(float64(max(W, H))/1100)))
	g := &inkGrid{w: (W + step - 1) / step, h: (H + step - 1) / step, step: step}
	g.threshold = inkThreshold(src)
	g.ink = make([]bool, g.w*g.h)
	for y := range H {
		row := src.Pix[y*src.Stride:][:W]
		for x, v := range row {
			if v < g.threshold {
				g.ink[y/step*g.w+x/step] = true
			}
		}
	}
	g.dropBackdrop()
	g.dropSpecks()
	return g
}

// inkThreshold sits a little below the paper colour, the most common light tone.
func inkThreshold(src *image.Gray) uint8 {
	var hist [256]int
	W := src.Rect.Dx()
	for y := range src.Rect.Dy() {
		for _, v := range src.Pix[y*src.Stride:][:W] {
			hist[v]++
		}
	}
	paper := 128
	for v := 128; v < 256; v++ {
		if hist[v] >= hist[paper] {
			paper = v
		}
	}
	return uint8(min(200, max(90, paper-40)))
}

// dropBackdrop erases a dark surround, as in a screenshot of a PDF viewer. A
// label's own border also touches the edges but is thin, so it is kept.
func (g *inkGrid) dropBackdrop() {
	covered := func(inset int) float64 {
		n, hit := 0, 0
		for x := inset; x < g.w-inset; x++ {
			for _, y := range [2]int{inset, g.h - 1 - inset} {
				n++
				if g.ink[y*g.w+x] {
					hit++
				}
			}
		}
		for y := inset; y < g.h-inset; y++ {
			for _, x := range [2]int{inset, g.w - 1 - inset} {
				n++
				if g.ink[y*g.w+x] {
					hit++
				}
			}
		}
		return float64(hit) / float64(max(n, 1))
	}
	deep := max(4, min(g.w, g.h)/50)
	if min(g.w, g.h) < 4*deep || covered(0) < 0.5 || covered(deep) < 0.5 {
		return
	}
	labels, boxes := components(g.ink, g.w, g.h)
	touches := make([]bool, len(boxes))
	for i, l := range labels {
		if x, y := i%g.w, i/g.w; l >= 0 && (x == 0 || y == 0 || x == g.w-1 || y == g.h-1) {
			touches[l] = true
		}
	}
	for i, l := range labels {
		if l >= 0 && touches[l] {
			g.ink[i] = false
		}
	}
}

// dropSpecks erases isolated dots left by scanning.
func (g *inkGrid) dropSpecks() {
	near := dilate(g.ink, g.w, g.h, 3)
	labels, boxes := components(near, g.w, g.h)
	count := make([]int, len(boxes))
	for i, on := range g.ink {
		if on {
			count[labels[i]]++
		}
	}
	for i, on := range g.ink {
		if on && count[labels[i]] <= 4 {
			g.ink[i] = false
		}
	}
}

func (g *inkGrid) content() (image.Rectangle, bool) {
	var r image.Rectangle
	for i, on := range g.ink {
		if on {
			r = r.Union(image.Rect(i%g.w, i/g.w, i%g.w+1, i/g.w+1))
		}
	}
	return r, !r.Empty()
}

type block struct {
	rect       image.Rectangle
	separation float64 // grid cells of extra gap before it joins a neighbour
}

// linkRules joins parallel rules that start and end in line. Carrier labels are
// divided by full-width rules, so this outlines labels that have no border and
// holds together ones with wide empty areas.
func (g *inkGrid) linkRules(cells float64, reach int) {
	g.linked = slices.Clone(g.ink)
	// A rule is at least one cell long, however coarse the grid.
	minLen, tol := max(1, int(1.5*cells)), int(0.05*cells)+1
	type rule struct{ line, from, to int }
	for axis := range 2 {
		lines, n := g.h, g.w
		at := func(line, i int) int { return line*g.w + i }
		if axis == 1 {
			lines, n = g.w, g.h
			at = func(line, i int) int { return i*g.w + line }
		}
		var rules []rule
		for l := range lines {
			for i := 0; i < n; {
				from := i
				for i < n && g.ink[at(l, i)] {
					i++
				}
				if i-from >= minLen {
					rules = append(rules, rule{l, from, i - 1})
				}
				i++
			}
		}
		for i, b := range rules {
			for j := i - 1; j >= 0 && b.line-rules[j].line <= reach; j-- {
				a := rules[j]
				if a.line == b.line || max(a.from-b.from, b.from-a.from, a.to-b.to, b.to-a.to) > tol {
					continue
				}
				for l := a.line; l <= b.line; l++ {
					g.linked[at(l, max(a.from, b.from))] = true
					g.linked[at(l, min(a.to, b.to))] = true
				}
				break
			}
		}
	}
}

// clusters returns every block that forms as the joining gap grows.
func (g *inkGrid) clusters(mask []bool, cells float64) []block {
	type seen struct{ first, last int }
	found := map[image.Rectangle]seen{}
	var order []image.Rectangle
	var gaps []int
	limit := int(math.Max(8, 0.35*cells)) // radius; joins gaps of twice this
	for r := 0; r <= limit; r += max(1, r/4) {
		gaps = append(gaps, r)
	}
	for i, r := range gaps {
		labels, boxes := components(dilate(mask, g.w, g.h, r), g.w, g.h)
		tight := make([]image.Rectangle, len(boxes))
		for j, on := range g.ink {
			if on {
				x, y := j%g.w, j/g.w
				b := &tight[labels[j]]
				if b.Empty() {
					*b = image.Rect(x, y, x+1, y+1)
					continue
				}
				b.Min.X, b.Max.X = min(b.Min.X, x), max(b.Max.X, x+1)
				b.Max.Y = y + 1
			}
		}
		for _, b := range tight {
			if b.Dx()*b.Dy() < g.w*g.h/25 {
				continue
			}
			s, ok := found[b]
			if !ok {
				s.first = i
				order = append(order, b)
			}
			s.last = i
			found[b] = s
		}
	}
	out := make([]block, 0, len(order))
	for _, b := range order {
		s := found[b]
		sep := math.Inf(1)
		if s.last+1 < len(gaps) {
			sep = 2 * float64(gaps[s.last+1]-gaps[s.first])
		}
		out = append(out, block{b, sep})
	}
	return out
}

// peeled returns r with runs of edge rows (or columns) removed at white gaps,
// never removing anything that contains a barcode.
func (g *inkGrid) peeled(r image.Rectangle, bars []image.Point) []block {
	var out []block
	for _, vertical := range []bool{true, false} {
		n, m := r.Dy(), r.Dx()
		if !vertical {
			n, m = m, n
		}
		used := make([]bool, n)
		for i := range n {
			for j := range m {
				x, y := r.Min.X+j, r.Min.Y+i
				if !vertical {
					x, y = r.Min.X+i, r.Min.Y+j
				}
				if g.ink[y*g.w+x] {
					used[i] = true
					break
				}
			}
		}
		barMin, barMax := n, 0
		for _, p := range bars {
			if p.In(r) {
				v := p.Y - r.Min.Y
				if !vertical {
					v = p.X - r.Min.X
				}
				barMin, barMax = min(barMin, v), max(barMax, v+1)
			}
		}
		if barMax == 0 {
			return nil
		}
		type cut struct{ at, gap int }
		heads, tails := []cut{{0, 0}}, []cut{{n, 0}}
		for i := 0; i < n; {
			if used[i] {
				i++
				continue
			}
			j := i
			for j < n && !used[j] {
				j++
			}
			if j <= barMin && j <= n/2 {
				heads = append(heads, cut{j, j - i})
			}
			if i >= barMax && i >= n/2 {
				tails = append(tails, cut{i, j - i})
			}
			i = j
		}
		// Tiny gaps are just line spacing; keep the most distinct few.
		widest := func(c []cut) []cut {
			slices.SortFunc(c[1:], func(a, b cut) int { return b.gap - a.gap })
			return c[:min(len(c), 12)]
		}
		for _, a := range widest(heads) {
			for _, b := range widest(tails) {
				if a.gap == 0 && b.gap == 0 {
					continue
				}
				gap := math.Inf(1)
				if a.gap > 0 {
					gap = float64(a.gap)
				}
				if b.gap > 0 {
					gap = math.Min(gap, float64(b.gap))
				}
				p := image.Rect(r.Min.X, r.Min.Y+a.at, r.Max.X, r.Min.Y+b.at)
				if !vertical {
					p = image.Rect(r.Min.X+a.at, r.Min.Y, r.Min.X+b.at, r.Max.Y)
				}
				if p = g.tighten(p); !p.Empty() {
					out = append(out, block{p, gap})
				}
			}
		}
	}
	return out
}

// tighten shrinks r to the ink inside it.
func (g *inkGrid) tighten(r image.Rectangle) image.Rectangle {
	t := image.Rectangle{Min: r.Max, Max: r.Min}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if g.ink[y*g.w+x] {
				t.Min.X, t.Max.X = min(t.Min.X, x), max(t.Max.X, x+1)
				t.Min.Y, t.Max.Y = min(t.Min.Y, y), max(t.Max.Y, y+1)
			}
		}
	}
	return t
}

// framed reports whether lines, printed or implied by linkRules, run along all four sides of r.
func (g *inkGrid) framed(r image.Rectangle) bool {
	const depth = 4
	if r.Dx() < 4*depth || r.Dy() < 4*depth {
		return false
	}
	side := func(n int, at func(i, d int) (int, int)) bool {
		hit := 0
		for i := range n {
			for d := range depth {
				if x, y := at(i, d); g.linked[y*g.w+x] {
					hit++
					break
				}
			}
		}
		return float64(hit) >= 0.8*float64(n)
	}
	return side(r.Dx(), func(i, d int) (int, int) { return r.Min.X + i, r.Min.Y + d }) &&
		side(r.Dx(), func(i, d int) (int, int) { return r.Min.X + i, r.Max.Y - 1 - d }) &&
		side(r.Dy(), func(i, d int) (int, int) { return r.Min.X + d, r.Min.Y + i }) &&
		side(r.Dy(), func(i, d int) (int, int) { return r.Max.X - 1 - d, r.Min.Y + i })
}

// barcodes returns the grid positions of tiles that look like part of a linear
// barcode: many light/dark changes along one axis and almost none along the
// other. Text changes along both.
func (g *inkGrid) barcodes(src *image.Gray) []image.Point {
	W, H := src.Rect.Dx(), src.Rect.Dy()
	size := max(8, max(W, H)/110)
	cols, rows := W/size, H/size
	if cols == 0 || rows == 0 {
		return nil
	}
	dark := func(x, y int) bool { return src.Pix[y*src.Stride+x] < g.threshold }
	var out []image.Point
	for axis := range 2 {
		hit := make([]bool, cols*rows)
		for i := range hit {
			x0, y0 := i%cols*size, i/cols*size
			across, along := 0, 0
			for y := y0; y < y0+size; y++ {
				for x := x0; x < x0+size; x++ {
					if x+1 < x0+size && dark(x, y) != dark(x+1, y) {
						across++
					}
					if y+1 < y0+size && dark(x, y) != dark(x, y+1) {
						along++
					}
				}
			}
			if axis == 1 {
				across, along = along, across
			}
			hit[i] = across >= size && along*8 <= across
		}
		// A wide bar can leave a tile without changes; bridge single misses.
		labels, boxes := components(dilate(hit, cols, rows, 1), cols, rows)
		for i, l := range labels {
			if !hit[i] {
				continue
			}
			w, h := boxes[l].Dx()-2, boxes[l].Dy()-2
			if axis == 1 {
				w, h = h, w
			}
			if w >= 5 && h >= 2 {
				out = append(out, image.Pt((i%cols*size+size/2)/g.step, (i/cols*size+size/2)/g.step))
			}
		}
	}
	return out
}

func sumBars(bars []image.Point, r image.Rectangle) int {
	n := 0
	for _, p := range bars {
		if p.In(r) {
			n++
		}
	}
	return n
}

// dilate grows every set cell by r in all directions (a square brush).
func dilate(in []bool, w, h, r int) []bool {
	if r == 0 {
		return in
	}
	pass := func(src []bool, lines, n, lineStep, step int) []bool {
		dst := make([]bool, len(src))
		for l := range lines {
			base := l * lineStep
			until := -1
			for i := range n + r {
				if i < n && src[base+i*step] {
					until = i + 2*r
				}
				if i >= r && i <= until {
					dst[base+(i-r)*step] = true
				}
			}
		}
		return dst
	}
	return pass(pass(in, h, w, w, 1), w, h, 1, w)
}

// components labels 8-connected regions; unset cells get -1.
func components(on []bool, w, h int) ([]int32, []image.Rectangle) {
	labels := make([]int32, len(on))
	for i := range labels {
		labels[i] = -1
	}
	var boxes []image.Rectangle
	var stack []int
	for start, set := range on {
		if !set || labels[start] >= 0 {
			continue
		}
		id := int32(len(boxes))
		x, y := start%w, start/w
		box := image.Rect(x, y, x+1, y+1)
		labels[start] = id
		stack = append(stack[:0], start)
		for len(stack) > 0 {
			p := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			px, py := p%w, p/w
			box.Min.X, box.Max.X = min(box.Min.X, px), max(box.Max.X, px+1)
			box.Min.Y, box.Max.Y = min(box.Min.Y, py), max(box.Max.Y, py+1)
			for ny := max(0, py-1); ny <= min(h-1, py+1); ny++ {
				for nx := max(0, px-1); nx <= min(w-1, px+1); nx++ {
					if q := ny*w + nx; on[q] && labels[q] < 0 {
						labels[q] = id
						stack = append(stack, q)
					}
				}
			}
		}
		boxes = append(boxes, box)
	}
	return labels, boxes
}
