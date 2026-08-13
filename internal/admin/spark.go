package admin

import (
	"strconv"
	"strings"
)

// Sparklines are computed here rather than drawn by a charting library. The
// admin UI ships inside the binary and must work offline on a laptop, so the
// dashboard's time series are emitted as plain SVG geometry from the metrics
// ring buffer — no JavaScript, no CDN, no build step.

const (
	sparkW      = 240 // viewBox units; the SVG scales to its container
	sparkH      = 36
	sparkPad    = 2 // keeps the stroke off the top and bottom edges
	sparkWindow = 60
)

// Sparkline is precomputed SVG geometry for one metric series.
type Sparkline struct {
	Label  string
	Points string // polyline: the trace itself
	Area   string // polygon: the same trace closed to the baseline
	Peak   uint64
	Now    uint64
	Unit   string
	Empty  bool // no samples yet, or every sample is zero
}

// buildSparkline maps the tail of vals onto the SVG viewBox. A flat zero
// series is reported as Empty so the template can say "no traffic yet" instead
// of drawing a misleading line along the floor.
func buildSparkline(label, unit string, vals []uint64) Sparkline {
	s := Sparkline{Label: label, Unit: unit, Empty: true}
	if len(vals) == 0 {
		return s
	}
	if len(vals) > sparkWindow {
		vals = vals[len(vals)-sparkWindow:]
	}

	var peak uint64
	for _, v := range vals {
		if v > peak {
			peak = v
		}
	}
	s.Peak = peak
	s.Now = vals[len(vals)-1]
	if peak == 0 {
		return s
	}
	s.Empty = false

	// A single sample can't describe a slope; draw it as a flat line so the
	// panel doesn't jump between "empty" and "chart" on the second tick.
	step := 0.0
	if len(vals) > 1 {
		step = float64(sparkW) / float64(len(vals)-1)
	}
	usable := float64(sparkH - 2*sparkPad)

	var pts strings.Builder
	for i, v := range vals {
		x := float64(i) * step
		if len(vals) == 1 {
			x = float64(sparkW)
		}
		y := float64(sparkH-sparkPad) - (float64(v)/float64(peak))*usable
		if i > 0 {
			pts.WriteByte(' ')
		}
		pts.WriteString(coord(x))
		pts.WriteByte(',')
		pts.WriteString(coord(y))
	}
	s.Points = pts.String()

	// Close the trace down to the baseline and back to make the fill.
	first := "0," + strconv.Itoa(sparkH)
	if len(vals) == 1 {
		first = strconv.Itoa(sparkW) + "," + strconv.Itoa(sparkH)
	}
	s.Area = first + " " + s.Points + " " + strconv.Itoa(sparkW) + "," + strconv.Itoa(sparkH)
	return s
}

// coord trims float noise out of the emitted path data.
func coord(f float64) string {
	return strconv.FormatFloat(f, 'f', 1, 64)
}

// sparkData is the dashboard's live panel: the three series worth watching
// while debugging, plus the window they cover.
type sparkData struct {
	Connections Sparkline
	In          Sparkline
	Out         Sparkline
	Window      int
}

func (s *Server) sparkData() sparkData {
	snap := s.Metrics.Snapshot()
	open := make([]uint64, 0, len(snap.Samples))
	in := make([]uint64, 0, len(snap.Samples))
	out := make([]uint64, 0, len(snap.Samples))
	for _, sample := range snap.Samples {
		open = append(open, uint64(sample.ConnectionsOpen))
		in = append(in, sample.MessagesReceived)
		out = append(out, sample.MessagesSent)
	}
	window := len(snap.Samples)
	if window > sparkWindow {
		window = sparkWindow
	}
	return sparkData{
		Connections: buildSparkline("Open connections", "", open),
		In:          buildSparkline("Messages in", "/s", in),
		Out:         buildSparkline("Messages out", "/s", out),
		Window:      window,
	}
}
