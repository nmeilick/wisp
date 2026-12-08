//go:build wisp_fonts_medium && !wisp_fonts_full

package fonts

const packName = "medium"

// packFamilies returns the built-in TrueType families of this font pack, in the order "default" lists them.
func packFamilies() []builtinFamily { return []builtinFamily{jetbrainsFamily()} }
