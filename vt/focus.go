package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// EncodeFocus encodes a focus report (CSI I or CSI O). Send it only while the
// program has mode 1004 (ModeFocusEvent) set.
func (t *Terminal) EncodeFocus(ev FocusEvent) ([]byte, error) {
	return t.encode("ghostty_focus_encode", func(m *engine.Module, buf, n, out int32) int32 {
		return m.Xghostty_focus_encode(int32(ev), buf, n, out)
	})
}
