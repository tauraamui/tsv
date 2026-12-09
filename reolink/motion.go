package reolink

import (
	"context"
	"encoding/json"
	"fmt"
)

// MotionArea is where the camera's own motion detection looks: a grid of
// Rows × Cols cells over the whole picture, row by row from the top left,
// true where it watches for motion.
type MotionArea struct {
	Cols, Rows int
	Cells      []bool
}

// String is the grid as the camera writes it: "1" watched, "0" not.
func (a MotionArea) String() string {
	b := make([]byte, len(a.Cells))
	for i, on := range a.Cells {
		b[i] = '0'
		if on {
			b[i] = '1'
		}
	}
	return string(b)
}

// Watched counts the cells watched.
func (a MotionArea) Watched() int {
	n := 0
	for _, on := range a.Cells {
		if on {
			n++
		}
	}
	return n
}

type scope struct {
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
	Table string `json:"table"`
}

// mdAlarm reads the motion settings, the scope decoded and everything
// else kept as the camera gave it, to be written back unchanged.
func (c *Client) mdAlarm(ctx context.Context) (map[string]json.RawMessage, MotionArea, error) {
	var v struct {
		MdAlarm map[string]json.RawMessage `json:"MdAlarm"`
	}
	if err := c.authed(ctx, "GetMdAlarm", map[string]any{"channel": 0}, &v); err != nil {
		return nil, MotionArea{}, err
	}
	var s scope
	if err := json.Unmarshal(v.MdAlarm["scope"], &s); err != nil {
		return nil, MotionArea{}, fmt.Errorf("reolink GetMdAlarm: scope: %w", err)
	}
	if s.Cols <= 0 || s.Rows <= 0 || len(s.Table) != s.Cols*s.Rows {
		return nil, MotionArea{}, fmt.Errorf("reolink GetMdAlarm: %d×%d grid with %d cells", s.Cols, s.Rows, len(s.Table))
	}
	a := MotionArea{Cols: s.Cols, Rows: s.Rows, Cells: make([]bool, len(s.Table))}
	for i := range s.Table {
		a.Cells[i] = s.Table[i] == '1'
	}
	return v.MdAlarm, a, nil
}

// MotionArea reads where the camera's motion detection looks.
func (c *Client) MotionArea(ctx context.Context) (MotionArea, error) {
	_, a, err := c.mdAlarm(ctx)
	return a, err
}

// SetMotionArea changes where the camera's motion detection looks, leaving
// its other motion settings (sensitivity and its schedule) as they are.
func (c *Client) SetMotionArea(ctx context.Context, a MotionArea) error {
	md, cur, err := c.mdAlarm(ctx)
	if err != nil {
		return err
	}
	if a.Cols != cur.Cols || a.Rows != cur.Rows || len(a.Cells) != a.Cols*a.Rows {
		return fmt.Errorf("reolink: motion area %d×%d, camera's is %d×%d", a.Cols, a.Rows, cur.Cols, cur.Rows)
	}
	b, err := json.Marshal(scope{Cols: a.Cols, Rows: a.Rows, Table: a.String()})
	if err != nil {
		return err
	}
	md["scope"] = b
	return c.authed(ctx, "SetMdAlarm", map[string]any{"MdAlarm": md}, nil)
}
