//go:build wisp_fonts_full

package fonts

import _ "embed"

const packName = "full"

var (
	//go:embed assets/julia-Regular.bin
	juliaRegular []byte
	//go:embed assets/julia-Bold.bin
	juliaBold []byte
	//go:embed assets/nerd-Regular.bin
	nerdRegular []byte
	//go:embed assets/cjk-Regular.otf
	cjkRegular []byte
)

// packFamilies returns the built-in TrueType families of this font pack, in the order "default" lists them.
func packFamilies() []builtinFamily {
	return []builtinFamily{
		jetbrainsFamily(),
		{name: "julia", blobs: [4][]byte{juliaRegular, juliaBold, nil, nil}},
		{name: "nerd", blobs: [4][]byte{nerdRegular, nil, nil, nil}},
		// Its CFF outlines barely deflate, so it is embedded as is and read in place.
		{name: "cjk", blobs: [4][]byte{cjkRegular, nil, nil, nil}, stored: true},
	}
}
