package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// Search finds a string in the terminal, scrollback included, on the active
// screen. Matching is byte-exact except that ASCII letters match regardless
// of case. A Search belongs to its terminal; after the terminal closes, its
// methods fail with ErrClosed.
//
// Run brings the search up to date in one call. For large scrollback, drive
// it in steps with Feed and Tick instead.
type Search struct {
	t *Terminal
	h int32 // GhosttySearch
}

// NewSearch creates an idle search with no needle.
func (t *Terminal) NewSearch() (*Search, error) {
	var s *Search
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_search_new", m.Xghostty_search_new(0, p, t.h)); err != nil {
			return err
		}
		s = &Search{t: t, h: int32(t.in.U32(p))}
		return nil
	})
	return s, err
}

func (s *Search) do(f func(m *engine.Module) error) error {
	if s.h == 0 {
		return ErrClosed
	}
	return s.t.in.Do(f)
}

// SetNeedle sets the string to look for and restarts the search; setting
// the current needle again keeps the results. An empty needle makes the
// search idle.
func (s *Search) SetNeedle(needle string) error {
	return s.do(func(m *engine.Module) error {
		var p int32
		if needle != "" {
			var err error
			if p, err = s.t.in.Alloc(szString); err != nil {
				return err
			}
			if err := s.t.in.PutGhosttyString(p, needle); err != nil {
				return err
			}
		}
		return check("ghostty_search_set", m.Xghostty_search_set(s.h, searchOptionNeedle, p))
	})
}

// Needle returns the current needle.
func (s *Search) Needle() string {
	var v string
	_ = s.get(searchDataNeedle, szString, func(p int32) { v = s.t.in.GhosttyString(p) })
	return v
}

// SetScroll sets whether selecting a match scrolls the viewport to it.
func (s *Search) SetScroll(mode SearchScroll) error {
	return s.do(func(m *engine.Module) error {
		p, err := s.t.in.Alloc(4)
		if err != nil {
			return err
		}
		s.t.in.PutI32(p, int32(mode))
		return check("ghostty_search_set", m.Xghostty_search_set(s.h, searchOptionSelectScroll, p))
	})
}

// Run feeds and ticks until the search has caught up with the terminal.
func (s *Search) Run() error {
	return s.do(func(m *engine.Module) error { return check("ghostty_search_run", m.Xghostty_search_run(s.h)) })
}

// Feed reads a bounded amount of the terminal into the search. Keep feeding
// while the search is in use: it is the only way the search sees changes.
func (s *Search) Feed() error {
	return s.do(func(m *engine.Module) error { return check("ghostty_search_feed", m.Xghostty_search_feed(s.h)) })
}

// Tick makes a bounded amount of progress on data already fed, and returns
// the status afterwards.
func (s *Search) Tick() (SearchStatus, error) {
	var st SearchStatus
	err := s.do(func(m *engine.Module) error {
		p, err := s.t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_search_tick", m.Xghostty_search_tick(s.h, p)); err != nil {
			return err
		}
		st = SearchStatus(s.t.in.I32(p))
		return nil
	})
	return st, err
}

// Next selects the next older match, wrapping to the newest after the
// oldest.
func (s *Search) Next() error {
	return s.do(func(m *engine.Module) error {
		return check("ghostty_search_select_next", m.Xghostty_search_select_next(s.h))
	})
}

// Prev selects the next newer match, wrapping to the oldest after the
// newest.
func (s *Search) Prev() error {
	return s.do(func(m *engine.Module) error {
		return check("ghostty_search_select_prev", m.Xghostty_search_select_prev(s.h))
	})
}

func (s *Search) get(key, size int32, read func(p int32)) error {
	return s.do(func(m *engine.Module) error {
		p, err := s.t.in.Alloc(size)
		if err != nil {
			return err
		}
		if err := check("ghostty_search_get", m.Xghostty_search_get(s.h, key, p)); err != nil {
			return err
		}
		read(p)
		return nil
	})
}

// Status returns the search's progress.
func (s *Search) Status() SearchStatus {
	var st SearchStatus
	_ = s.get(searchDataStatus, 4, func(p int32) { st = SearchStatus(s.t.in.I32(p)) })
	return st
}

// Total returns the number of matches found so far.
func (s *Search) Total() int {
	var n int
	_ = s.get(searchDataTotalMatches, 4, func(p int32) { n = int(s.t.in.U32(p)) })
	return n
}

// Selected returns the index of the selected match in Matches order (0 is
// the newest) and the match itself. ok is false when nothing is selected.
func (s *Search) Selected() (index int, match Selection, ok bool) {
	_ = s.do(func(m *engine.Module) error {
		p, err := s.t.in.Alloc(4 + szSelection)
		if err != nil {
			return err
		}
		if m.Xghostty_search_get(s.h, searchDataSelectedIndex, p) != resultSuccess ||
			m.Xghostty_search_get(s.h, searchDataSelectedMatch, p+4) != resultSuccess {
			return nil
		}
		index = int(s.t.in.U32(p))
		match, err = s.t.readSelection(m, p+4)
		ok = err == nil
		return err
	})
	return index, match, ok
}

// Matches returns every match, newest first: from the bottom of the active
// area up through scrollback.
func (s *Search) Matches() ([]Selection, error) { return s.matches(searchDataMatches) }

// ViewportMatches returns the matches on the pages that cover the viewport,
// as of the last feed, for highlighting. It may include matches just outside
// the viewport.
func (s *Search) ViewportMatches() ([]Selection, error) { return s.matches(searchDataViewportMatches) }

func (s *Search) matches(key int32) ([]Selection, error) {
	var out []Selection
	err := s.do(func(m *engine.Module) error {
		buf, err := s.t.in.Alloc(szSelectionBuffer)
		if err != nil {
			return err
		}
		r := m.Xghostty_search_get(s.h, key, buf)
		if r == resultOutOfSpace {
			n := int32(s.t.in.U32(buf + offSelectionBufferLen))
			arr, err := s.t.in.Alloc(n * szSelection)
			if err != nil {
				return err
			}
			s.t.in.PutU32(buf+offSelectionBufferPtr, uint32(arr))
			s.t.in.PutU32(buf+offSelectionBufferCap, uint32(n))
			r = m.Xghostty_search_get(s.h, key, buf)
		}
		if err := check("ghostty_search_get", r); err != nil {
			return err
		}
		arr, n := int32(s.t.in.U32(buf+offSelectionBufferPtr)), int32(s.t.in.U32(buf+offSelectionBufferLen))
		out = make([]Selection, 0, n)
		for i := range n {
			sel, err := s.t.readSelection(m, arr+i*szSelection)
			if err != nil {
				return err
			}
			out = append(out, sel)
		}
		return nil
	})
	return out, err
}

// Close releases the search. It is idempotent and safe after the terminal
// closed.
func (s *Search) Close() error {
	if s.h == 0 || s.t.in.Closed() {
		s.h = 0
		return nil
	}
	h := s.h
	s.h = 0
	return s.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_search_free(h)
		return nil
	})
}
