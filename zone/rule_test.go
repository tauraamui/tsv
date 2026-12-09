package zone

import (
	"testing"
	"time"
)

// walk is a path through the given points, one every 200 ms (5 fps).
func walk(pts ...[2]float32) []Sample {
	out := make([]Sample, len(pts))
	for i, p := range pts {
		out[i] = Sample{TS: int64(i) * int64(200*time.Millisecond), X: p[0], Y: p[1]}
	}
	return out
}

// line is n evenly spaced points from a to b.
func line(a, b [2]float32, n int) [][2]float32 {
	out := make([][2]float32, n)
	for i := range out {
		f := float32(i) / float32(n-1)
		out[i] = [2]float32{a[0] + (b[0]-a[0])*f, a[1] + (b[1]-a[1])*f}
	}
	return out
}

func TestRules(t *testing.T) {
	// drive (zone_test.go): trapezoid, y 0.5..1, x 0.3..0.6 at the top, 0.1..0.9 at the bottom.
	in, enter, cross := Rule{How: In}, Rule{How: Enter}, Rule{How: Cross}
	stay := Rule{How: Stay, Stay: 2 * time.Second}
	for _, c := range []struct {
		name string
		path []Sample
		want map[How]bool // rules not listed must not match
	}{
		{"across, left to right", walk(line([2]float32{0.05, 0.75}, [2]float32{0.95, 0.75}, 12)...),
			map[How]bool{In: true, Enter: true, Cross: true}},
		{"up the drive and out of shot at the bottom", walk(line([2]float32{0.45, 0.3}, [2]float32{0.45, 0.99}, 12)...),
			map[How]bool{In: true, Enter: true, Cross: true}},
		{"onto the drive and back the same way", walk(append(line([2]float32{0.05, 0.8}, [2]float32{0.4, 0.8}, 6),
			line([2]float32{0.4, 0.8}, [2]float32{0.05, 0.8}, 6)...)...),
			map[How]bool{In: true, Enter: true}},
		{"clipping a corner", walk(line([2]float32{0.2, 0.45}, [2]float32{0.4, 0.55}, 6)...),
			map[How]bool{In: true, Enter: true}},
		{"standing on it for 3 s", walk(line([2]float32{0.45, 0.7}, [2]float32{0.46, 0.71}, 16)...),
			map[How]bool{In: true, Stay: true}},
		{"walking past above it", walk(line([2]float32{0.05, 0.4}, [2]float32{0.95, 0.4}, 12)...),
			map[How]bool{}},
	} {
		for _, r := range []Rule{in, enter, cross, stay} {
			if got := drive.Matches(r, c.path); got != c.want[r.How] {
				t.Errorf("%s: %s = %v", c.name, r.How, got)
			}
		}
	}
	if drive.Matches(in, nil) {
		t.Error("empty path matched")
	}
}

func TestParseRule(t *testing.T) {
	for in, want := range map[[2]string]Rule{
		{"", ""}:         {How: In},
		{"Cross", ""}:    {How: Cross},
		{"stay", ""}:     {How: Stay, Stay: DefaultStay},
		{"stay", "30"}:   {How: Stay, Stay: 30 * time.Second},
		{"stay", "1m"}:   {How: Stay, Stay: time.Minute},
		{"stay", "2.5"}:  {How: Stay, Stay: 2500 * time.Millisecond},
		{"enter", "999"}: {How: Enter},
	} {
		if got, err := ParseRule(in[0], in[1]); err != nil || got != want {
			t.Errorf("%v: %+v %v", in, got, err)
		}
	}
	for _, bad := range [][2]string{{"near", ""}, {"stay", "-1"}, {"stay", "2h"}, {"stay", "soon"}} {
		if _, err := ParseRule(bad[0], bad[1]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestIgnorable(t *testing.T) {
	road := Zone{Name: "road", Poly: []Point{{0, 0.1}, {1, 0.1}, {1, 0.3}, {0, 0.3}}, Ignore: true}
	zs := []Zone{drive, road}
	along := walk(line([2]float32{0.02, 0.2}, [2]float32{0.98, 0.2}, 20)...)
	if !Ignorable(zs, along) {
		t.Error("car along the road not ignorable")
	}
	// A few samples wobble just off the road (at the picture's sides): still
	// ignorable.
	wobble := append([]Sample(nil), along...)
	wobble[0].Y, wobble[1].Y, wobble[18].Y, wobble[19].Y = 0.31, 0.32, 0.33, 0.31
	if !Ignorable(zs, wobble) {
		t.Error("wobble across the road's edge counted")
	}
	// Mostly on the road but a step onto the drive: not.
	step := append([]Sample(nil), along...)
	step[10].Y = 0.55
	if Ignorable(zs, step) {
		t.Error("a step onto the drive ignored")
	}
	// Off the road and up the drive: not.
	turn := walk(append(line([2]float32{0, 0.2}, [2]float32{0.45, 0.2}, 8), line([2]float32{0.45, 0.35}, [2]float32{0.45, 0.9}, 8)...)...)
	if Ignorable(zs, turn) {
		t.Error("car turning onto the drive ignored")
	}
	road.Ignore = false
	if Ignorable([]Zone{drive, road}, along) || Ignorable(zs, nil) {
		t.Error("ignorable without ignore zones or without a path")
	}
	if got := Ignoring(zs); len(got) != 1 || got[0].Name != "road" {
		t.Errorf("Ignoring: %+v", got)
	}
}
