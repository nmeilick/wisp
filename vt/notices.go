package vt

import (
	"embed"
	"strings"
)

//go:embed third_party/README.md third_party/LICENSE-*
var thirdParty embed.FS

// Notices returns the third-party notices of the translated engine as one text: an overview followed by the
// licenses of Ghostty, the Zig standard library, uucode, and what uucode carries (Bjoern Hoehrmann's UTF-8 decoder
// and the Unicode data), each under a line naming its file. Programs that ship
// this package must include these notices, for example as a NOTICE file next to the binary or in an about screen.
func Notices() string {
	var b strings.Builder
	for i, name := range []string{"README.md", "LICENSE-ghostty", "LICENSE-zig", "LICENSE-uucode.md",
		"LICENSE-uucode-Bjoern_Hoehrmann", "LICENSE-uucode-unicode"} {
		data, err := thirdParty.ReadFile("third_party/" + name)
		if err != nil {
			// The files are embedded at build time; a missing one is a build mistake.
			panic("vt: notice " + name + " is not embedded")
		}
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("==> " + name + " <==\n\n")
		b.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			b.WriteString("\n")
		}
	}
	return b.String()
}
