// Command fontgen produces the font data that package render/fonts embeds, from pinned upstream sources.
//
// Usage, from the repository root:
//
//	go run ./render/internal/fontgen [-cache DIR] [-out render/fonts] [-only unifont,marks,emoji,packs]
//
// The committed data was made with Go 1.27.4 by exactly that command without flags.
//
// It downloads every source below into the cache directory (by default the user cache directory's wisp-fontgen),
// checks each by SHA-256, and writes:
//
//   - assets/unifont.bin: GNU Unifont 18.0.01, the whole Basic Multilingual Plane and U+1F000 to U+1FBFF, packed as
//     described in unifont.go. Licence: SIL OFL 1.1 (Unifont is also available under GPL 2 or later with the font
//     embedding exception; this repository uses the OFL).
//   - assets/emoji.bin: the color emoji atlas, the RGI emoji of Unicode 18.0 from Noto Color Emoji (googlefonts/noto-emoji
//     tag v2026-09-24-unicode18_0), each 48x48 premultiplied RGBA, in the format described in emoji.go. Licence: SIL
//     OFL 1.1.
//   - assets/marks.bin: the combining-mark and canonical composition tables (format in marks.go), from the Unicode
//     18.0.0 character database. Licence: Unicode License v3.
//   - assets/jetbrains-*.bin: JetBrains Mono 2.304 regular, bold, italic, and bold italic, raw deflate (medium and full
//     font packs). Licence: SIL OFL 1.1.
//   - assets/julia-*.bin: JuliaMono 0.63.2 regular and bold, raw deflate (full pack). Licence: SIL OFL 1.1.
//   - assets/nerd-Regular.bin: Symbols Nerd Font Mono 3.5.1, raw deflate (full pack). Licence: MIT.
//   - assets/cjk-Regular.otf: Noto Sans Mono CJK SC 2.004 regular, stored as is: its CFF outlines barely deflate (full
//     pack). Licence: SIL OFL 1.1.
//   - assets/licenses/: the licence file of every source.
//
// Deflated blobs start with the unpacked length as a little-endian uint32. The output depends only on the sources and
// the Go version's compress/flate.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// source is a pinned download.
type source struct {
	name   string // file name in the cache
	url    string
	sha256 string
}

// pinned lists the sources.
func pinned() []source {
	return []source{
		{"unifont-18.0.01.tar.gz", "https://unifoundry.com/pub/unifont/unifont-18.0.01/unifont-18.0.01.tar.gz",
			"eab60847aac34c8768765cecc7821faf50de2636187b452b9b5fa50a12b00bc3"},
		{"NotoColorEmoji.ttf", "https://raw.githubusercontent.com/googlefonts/noto-emoji/v2026-09-24-unicode18_0/2D/fonts/NotoColorEmoji.ttf",
			"15671215ab769fdc7162a045d56fd7d7e477c51b04e6b3c761d914d8fdd6cc44"},
		{"noto-emoji-LICENSE", "https://raw.githubusercontent.com/googlefonts/noto-emoji/v2026-09-24-unicode18_0/LICENSE",
			"500bb1ccf43df7bbb522112f9133a52b16e1c35e809632f5d8609b179152de5b"},
		{"emoji-sequences.txt", "https://www.unicode.org/Public/18.0.0/emoji/emoji-sequences.txt",
			"1823dce71f3dd9cb0ad1976797baee4ffbdc1909756f43af8ce4c57f732843a4"},
		{"emoji-zwj-sequences.txt", "https://www.unicode.org/Public/18.0.0/emoji/emoji-zwj-sequences.txt",
			"f61b5213bdf85a57741a9f903cb38d0f39a3d13be6ff4aca3b39857e859a9191"},
		{"UnicodeData.txt", "https://www.unicode.org/Public/18.0.0/ucd/UnicodeData.txt",
			"0736451de439ae7baf1425136617da495e09ee5afbe6e394374db7009ea08950"},
		{"CompositionExclusions.txt", "https://www.unicode.org/Public/18.0.0/ucd/CompositionExclusions.txt",
			"c759b100e9ae8960ae6b50fc5765950a7581fd9f30d4ef95f68f25a6d97e818e"},
		{"DerivedCoreProperties.txt", "https://www.unicode.org/Public/18.0.0/ucd/DerivedCoreProperties.txt",
			"09c928886a178fcafd93c29e4bd59073a058e5a100b716d425cb563ab50f68c9"},
		{"unicode-license.txt", "https://www.unicode.org/license.txt",
			"e7a93b009565cfce55919a381437ac4db883e9da2126fa28b91d12732bc53d96"},
		{"JetBrainsMono-2.304.zip", "https://github.com/JetBrains/JetBrainsMono/releases/download/v2.304/JetBrainsMono-2.304.zip",
			"6f6376c6ed2960ea8a963cd7387ec9d76e3f629125bc33d1fdcd7eb7012f7bbf"},
		{"JuliaMono-ttf.tar.gz", "https://github.com/cormullion/juliamono/releases/download/v0.63.2/JuliaMono-ttf.tar.gz",
			"be6517295198ec5c92bdbaad42f4f6f8d83f921d80512b79f54fe036add95c0c"},
		{"NerdFontsSymbolsOnly.zip", "https://github.com/ryanoasis/nerd-fonts/releases/download/v3.5.1/NerdFontsSymbolsOnly.zip",
			"fdca3682534f6f65e1ccb2345b0362ccf67d9b8eca7c8025330946e93e2473bc"},
		{"13_NotoSansMonoCJKsc.zip", "https://github.com/notofonts/noto-cjk/releases/download/Sans2.004/13_NotoSansMonoCJKsc.zip",
			"e252c39994f8a278676507600a955663c23c24a7827dc63a4300b2f7b427cd5d"},
	}
}

// maxSource bounds every download and archive member.
const maxSource = 128 << 20

func main() {
	cacheDir, _ := os.UserCacheDir()
	cache := flag.String("cache", filepath.Join(cacheDir, "wisp-fontgen"), "directory for the downloaded sources")
	out := flag.String("out", filepath.Join("render", "fonts"), "the render/fonts package directory")
	only := flag.String("only", "unifont,marks,emoji,packs", "comma-separated steps to run")
	flag.Parse()
	if err := run(*cache, *out, strings.Split(*only, ",")); err != nil {
		fmt.Fprintln(os.Stderr, "fontgen:", err)
		os.Exit(1)
	}
}

func run(cache, out string, steps []string) error {
	g := &gen{cache: cache, out: out}
	if err := os.MkdirAll(filepath.Join(out, "assets", "licenses"), 0o755); err != nil {
		return err
	}
	for _, step := range steps {
		var err error
		switch strings.TrimSpace(step) {
		case "unifont":
			err = g.unifont()
		case "marks":
			err = g.marks()
		case "emoji":
			err = g.emoji()
		case "packs":
			err = g.packs()
		default:
			err = fmt.Errorf("unknown step %q", step)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", step, err)
		}
	}
	return nil
}

type gen struct {
	cache, out string
}

// fetch returns the bytes of a pinned source, downloading it into the cache first if needed.
func (g *gen) fetch(name string) ([]byte, error) {
	sources := pinned()
	i := slices.IndexFunc(sources, func(s source) bool { return s.name == name })
	if i < 0 {
		return nil, fmt.Errorf("no source %q", name)
	}
	s := sources[i]
	path := filepath.Join(g.cache, s.name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data, err = download(s.url)
		if err == nil {
			err = checkSum(s, data)
		}
		if err == nil {
			err = os.MkdirAll(g.cache, 0o755)
		}
		if err == nil {
			err = os.WriteFile(path, data, 0o644)
		}
	}
	if err != nil {
		return nil, err
	}
	return data, checkSum(s, data)
}

func checkSum(s source, data []byte) error {
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != s.sha256 {
		return fmt.Errorf("%s: sha256 %s, want %s", s.name, got, s.sha256)
	}
	return nil
}

func download(url string) ([]byte, error) {
	fmt.Fprintln(os.Stderr, "fontgen: downloading", url)
	client := &http.Client{Timeout: 10 * time.Minute}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "wisp-fontgen")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSource+1))
	if err == nil && len(data) > maxSource {
		err = fmt.Errorf("%s: larger than %d bytes", url, maxSource)
	}
	return data, err
}

// member returns the archive member whose path ends in suffix, from a .zip or .tar.gz source.
func (g *gen) member(archive, suffix string) ([]byte, error) {
	data, err := g.fetch(archive)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(archive, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if f.Name == suffix || strings.HasSuffix(f.Name, "/"+suffix) {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return readLimited(rc)
			}
		}
		return nil, fmt.Errorf("%s has no %s", archive, suffix)
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, fmt.Errorf("%s has no %s: %w", archive, suffix, err)
		}
		if h.Name == suffix || strings.HasSuffix(h.Name, "/"+suffix) {
			return readLimited(tr)
		}
	}
}

func readLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSource+1))
	if err == nil && len(data) > maxSource {
		err = errors.New("archive member too large")
	}
	return data, err
}

func (g *gen) write(rel string, data []byte) error {
	path := filepath.Join(g.out, rel)
	fmt.Fprintf(os.Stderr, "fontgen: %s (%d bytes)\n", path, len(data))
	return os.WriteFile(path, data, 0o644)
}

func (g *gen) license(name string, data []byte) error {
	return g.write(filepath.Join("assets", "licenses", name), data)
}

// deflate returns the unpacked length as a little-endian uint32, then raw deflate of data at the best level.
func deflate(data []byte) []byte {
	var buf bytes.Buffer
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], uint32(len(data)))
	buf.Write(n[:])
	buf.Write(rawDeflate(data))
	return buf.Bytes()
}

func rawDeflate(data []byte) []byte {
	var buf bytes.Buffer
	w, _ := flate.NewWriter(&buf, flate.BestCompression)
	w.Write(data)
	w.Close()
	return buf.Bytes()
}

// packs writes the TrueType fonts of the medium and full font packs and their licences.
func (g *gen) packs() error {
	type file struct {
		archive, member, out string
		stored               bool
	}
	files := []file{
		{"JetBrainsMono-2.304.zip", "fonts/ttf/JetBrainsMono-Regular.ttf", "jetbrains-Regular.bin", false},
		{"JetBrainsMono-2.304.zip", "fonts/ttf/JetBrainsMono-Bold.ttf", "jetbrains-Bold.bin", false},
		{"JetBrainsMono-2.304.zip", "fonts/ttf/JetBrainsMono-Italic.ttf", "jetbrains-Italic.bin", false},
		{"JetBrainsMono-2.304.zip", "fonts/ttf/JetBrainsMono-BoldItalic.ttf", "jetbrains-BoldItalic.bin", false},
		{"JuliaMono-ttf.tar.gz", "JuliaMono-Regular.ttf", "julia-Regular.bin", false},
		{"JuliaMono-ttf.tar.gz", "JuliaMono-Bold.ttf", "julia-Bold.bin", false},
		{"NerdFontsSymbolsOnly.zip", "SymbolsNerdFontMono-Regular.ttf", "nerd-Regular.bin", false},
		{"13_NotoSansMonoCJKsc.zip", "NotoSansMonoCJKsc-Regular.otf", "cjk-Regular.otf", true},
	}
	for _, f := range files {
		data, err := g.member(f.archive, f.member)
		if err != nil {
			return err
		}
		if !f.stored {
			data = deflate(data)
		}
		if err := g.write(filepath.Join("assets", f.out), data); err != nil {
			return err
		}
	}
	licenses := []struct{ archive, member, out string }{
		{"JetBrainsMono-2.304.zip", "OFL.txt", "jetbrains-mono-OFL.txt"},
		{"JuliaMono-ttf.tar.gz", "LICENSE", "juliamono-LICENSE.txt"},
		{"NerdFontsSymbolsOnly.zip", "LICENSE", "nerd-fonts-LICENSE.txt"},
		{"13_NotoSansMonoCJKsc.zip", "LICENSE", "noto-cjk-LICENSE.txt"},
	}
	for _, l := range licenses {
		data, err := g.member(l.archive, l.member)
		if err != nil {
			return err
		}
		if err := g.license(l.out, data); err != nil {
			return err
		}
	}
	return nil
}
