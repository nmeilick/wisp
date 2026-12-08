package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// Version is the libghostty-vt release this package translates.
const Version = upstreamVersion

// Commit is the upstream commit of the release tag.
const Commit = upstreamCommit

// BuildInfo describes how the engine was built.
type BuildInfo struct {
	Version         string // the engine's own version string
	Optimize        OptimizeMode
	SIMD            bool
	KittyGraphics   bool
	TmuxControlMode bool
	Snapshot        bool
	Formatter       bool
	Selection       bool
	Search          bool
	RenderState     bool
	InputEncode     bool
	Color           bool
	GridIntrospect  bool
	GlyphProtocol   bool
}

// BuildInfo reports how the terminal's engine was built.
func (t *Terminal) BuildInfo() (BuildInfo, error) {
	var bi BuildInfo
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(szString)
		if err != nil {
			return err
		}
		flag := func(key int32) bool {
			t.in.PutU32(p, 0)
			m.Xghostty_build_info(key, p)
			return t.in.Bool(p)
		}
		if err := check("ghostty_build_info", m.Xghostty_build_info(buildInfoVersionString, p)); err != nil {
			return err
		}
		bi.Version = t.in.GhosttyString(p)
		if m.Xghostty_build_info(buildInfoOptimize, p) == resultSuccess {
			bi.Optimize = OptimizeMode(t.in.I32(p))
		}
		bi.SIMD = flag(buildInfoSimd)
		bi.KittyGraphics = flag(buildInfoKittyGraphics)
		bi.TmuxControlMode = flag(buildInfoTmuxControlMode)
		bi.Snapshot = flag(buildInfoFeatureSnapshot)
		bi.Formatter = flag(buildInfoFeatureFormatter)
		bi.Selection = flag(buildInfoFeatureSelection)
		bi.Search = flag(buildInfoFeatureSearch)
		bi.RenderState = flag(buildInfoFeatureRenderState)
		bi.InputEncode = flag(buildInfoFeatureInputEncode)
		bi.Color = flag(buildInfoFeatureColor)
		bi.GridIntrospect = flag(buildInfoFeatureGridIntrospection)
		bi.GlyphProtocol = flag(buildInfoFeatureGlyphProtocol)
		return nil
	})
	return bi, err
}
