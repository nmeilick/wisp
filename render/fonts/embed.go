package fonts

import _ "embed"

// The data every font pack has, made by render/internal/fontgen. The byte slices are read-only.
var (
	//go:embed assets/unifont.bin
	unifontBlob []byte
	//go:embed assets/emoji.bin
	emojiBlob []byte
	//go:embed assets/marks.bin
	marksBlob []byte
)
