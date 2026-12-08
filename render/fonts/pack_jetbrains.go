//go:build wisp_fonts_medium || wisp_fonts_full

package fonts

import _ "embed"

var (
	//go:embed assets/jetbrains-Regular.bin
	jetbrainsRegular []byte
	//go:embed assets/jetbrains-Bold.bin
	jetbrainsBold []byte
	//go:embed assets/jetbrains-Italic.bin
	jetbrainsItalic []byte
	//go:embed assets/jetbrains-BoldItalic.bin
	jetbrainsBoldItalic []byte
)

func jetbrainsFamily() builtinFamily {
	return builtinFamily{name: "jetbrains", blobs: [4][]byte{jetbrainsRegular, jetbrainsBold, jetbrainsItalic, jetbrainsBoldItalic}}
}
