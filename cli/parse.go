package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/render"
)

// parseColors reads the colors a session reports to its program: a theme name of package render (light, dark, ...)
// or "#rrggbb,#rrggbb", foreground first.
func parseColors(s string) (api.Colors, error) {
	t, err := render.ParseTheme(s)
	if err != nil {
		return api.Colors{}, err
	}
	return api.Colors{Fg: api.RGB(t.Fg.R, t.Fg.G, t.Fg.B), Bg: api.RGB(t.Bg.R, t.Bg.G, t.Bg.B)}, nil
}

// parseKeepEnded parses how long a server keeps ended sessions: a positive duration, or "off" for until they are
// removed, which it returns as a negative duration (service.Config.EndedRetention).
func parseKeepEnded(s string) (time.Duration, error) {
	if s == "off" {
		return -1, nil
	}
	d, err := parseDuration(s)
	if err == nil && d <= 0 {
		err = fmt.Errorf("%q: give a positive duration or off", s)
	}
	return d, err
}

// parseRecordSize reads a recording size limit: a size with K, M, or G, or "off" for none, which it returns as -1;
// empty means the server's default, 0.
func parseRecordSize(s string) (int64, error) {
	switch s {
	case "":
		return 0, nil
	case "off":
		return -1, nil
	}
	n, err := parseBytes(s)
	if err == nil && n == 0 {
		err = fmt.Errorf("%q: give a size above 0, or off", s)
	}
	return n, err
}

// parseDuration reads a DUR: a number with a unit (ms, s, m, h, d), several of them in a row (1m30s), or a plain 0.
// A unit is required so that "5" never means five nanoseconds or five seconds by guesswork.
func parseDuration(s string) (time.Duration, error) {
	if s == "0" {
		return 0, nil
	}
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	var total time.Duration
	rest := s
	for rest != "" {
		i := 0
		for i < len(rest) && (rest[i] >= '0' && rest[i] <= '9' || rest[i] == '.') {
			i++
		}
		if i == 0 {
			return 0, fmt.Errorf("duration %q: expected a number", s)
		}
		num := rest[:i]
		rest = rest[i:]
		j := 0
		for j < len(rest) && (rest[j] >= 'a' && rest[j] <= 'z') {
			j++
		}
		unit := rest[:j]
		rest = rest[j:]
		var mult time.Duration
		switch unit {
		case "ms":
			mult = time.Millisecond
		case "s":
			mult = time.Second
		case "m":
			mult = time.Minute
		case "h":
			mult = time.Hour
		case "d":
			mult = 24 * time.Hour
		case "":
			return 0, fmt.Errorf("duration %q needs a unit: ms, s, m, h, or d", s)
		default:
			return 0, fmt.Errorf("duration %q: unknown unit %q", s, unit)
		}
		v, err := strconv.ParseFloat(num, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("duration %q: bad number %q", s, num)
		}
		d := time.Duration(v * float64(mult))
		if v*float64(mult) > float64(1<<62) {
			return 0, fmt.Errorf("duration %q is too long", s)
		}
		total += d
	}
	return total, nil
}

// durationFlag is a pflag.Value for DUR flags.
type durationFlag struct {
	d   *time.Duration
	set bool
}

func (f *durationFlag) String() string {
	if f.d == nil || !f.set {
		return ""
	}
	return formatDuration(*f.d)
}

func (f *durationFlag) Set(s string) error {
	d, err := parseDuration(s)
	if err != nil {
		return err
	}
	*f.d = d
	f.set = true
	return nil
}

func (f *durationFlag) Type() string { return "DUR" }

// formatDuration writes a duration compactly: 1m30s, 500ms, 2h.
func formatDuration(d time.Duration) string {
	if d == 0 {
		return "0"
	}
	if d < time.Second {
		return strconv.FormatInt(d.Milliseconds(), 10) + "ms"
	}
	s := d.Round(time.Millisecond).String()
	s = strings.TrimSuffix(s, "0s")
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// formatAge writes an age as the largest whole unit: 5s, 3m, 2h, 4d.
func formatAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// parseSize reads WxH, each side 1 to 1000 cells.
func parseSize(s string) (cols, rows int, err error) {
	w, h, ok := strings.Cut(strings.ToLower(s), "x")
	if !ok {
		return 0, 0, fmt.Errorf("size %q: expected WxH, such as 120x40", s)
	}
	cols, err1 := strconv.Atoi(w)
	rows, err2 := strconv.Atoi(h)
	if err1 != nil || err2 != nil || cols < 1 || rows < 1 || cols > api.MaxCols || rows > api.MaxRows {
		return 0, 0, fmt.Errorf("size %q: expected WxH with each side 1 to %d", s, api.MaxCols)
	}
	return cols, rows, nil
}

// parseBytes reads a byte count with an optional K, M, or G suffix (powers of 1024).
func parseBytes(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := int64(1)
	switch strings.ToUpper(s[len(s)-1:]) {
	case "K":
		mult = 1 << 10
	case "M":
		mult = 1 << 20
	case "G":
		mult = 1 << 30
	}
	num := s
	if mult != 1 {
		num = s[:len(s)-1]
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 || n > (1<<40)/mult {
		return 0, fmt.Errorf("size %q: expected bytes, optionally with K, M, or G", s)
	}
	return n * mult, nil
}

// parseRegion reads R:C:H:W, a 1-based rectangle: row, column, rows, columns.
func parseRegion(s string) (*api.Region, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 4 {
		return nil, fmt.Errorf("region %q: expected ROW:COL:ROWS:COLS", s)
	}
	var v [4]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("region %q: each part is a number from 1", s)
		}
		v[i] = n
	}
	return &api.Region{Row: v[0], Col: v[1], Rows: v[2], Cols: v[3]}, nil
}

// parseKV splits K=V; the value may be empty.
func parseKV(s, what string) (string, string, error) {
	k, v, ok := strings.Cut(s, "=")
	if !ok || k == "" {
		return "", "", fmt.Errorf("%s %q: expected KEY=VALUE", what, s)
	}
	return k, v, nil
}

// parseEscapeKey reads the attach escape key: ^X, <C-x>, Ctrl-X, C-x, or one ASCII character.
func parseEscapeKey(s string) (byte, error) {
	if s == "" {
		return 0, fmt.Errorf("empty key")
	}
	ctrl := func(c byte) (byte, error) {
		switch {
		case c >= 'a' && c <= 'z':
			return c - 'a' + 1, nil
		case c >= 'A' && c <= 'Z':
			return c - 'A' + 1, nil
		case c >= '@' && c <= '_':
			return c - '@', nil
		}
		return 0, fmt.Errorf("key %q: Ctrl goes with a letter or one of @[\\]^_", s)
	}
	lower := strings.ToLower(s)
	switch {
	case len(s) == 2 && s[0] == '^':
		return ctrl(s[1])
	case strings.HasPrefix(lower, "<c-") && strings.HasSuffix(s, ">") && len(s) == 5:
		return ctrl(s[3])
	case strings.HasPrefix(lower, "ctrl-") && len(s) == 6:
		return ctrl(s[5])
	case strings.HasPrefix(lower, "ctrl+") && len(s) == 6:
		return ctrl(s[5])
	case strings.HasPrefix(lower, "c-") && len(s) == 3:
		return ctrl(s[2])
	case len(s) == 1 && s[0] >= 0x20 && s[0] < 0x7f:
		return s[0], nil
	}
	return 0, fmt.Errorf("key %q: expected ^X, <C-x>, Ctrl-X, or one character", s)
}
