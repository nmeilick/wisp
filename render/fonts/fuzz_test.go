package fonts

import (
	"os"
	"path/filepath"
	"testing"
)

// fuzzStrike parses data with parse and draws a few glyphs of every strike: it must never panic.
func fuzzStrike(f *testing.F, parse func([]byte) (*strikeFont, error), seeds ...string) {
	for _, s := range seeds {
		data, err := os.ReadFile(filepath.Join("testdata", s))
		if err != nil {
			f.Fatal(err)
		}
		if raw, err := gunzip(data, maxFileSize); err == nil {
			data = raw
		}
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		sf, err := parse(data)
		if err != nil {
			return
		}
		for s := range sf.strikes {
			if _, err := sf.metrics(s); err != nil {
				continue
			}
			for _, cp := range []rune{' ', 'A', 'B', 0xE9} {
				if gid, ok := sf.src.index(cp); ok {
					sf.render(s, gid, true, ttBox{width: 16, height: 16, baseline: 12, centre: cp == 0xE9})
				}
			}
		}
	})
}

func FuzzBDF(f *testing.F) {
	f.Add([]byte("STARTFONT 2.1\nFONTBOUNDINGBOX 8 8 0 0\nSTARTPROPERTIES 3\nPIXEL_SIZE 8\nCHARSET_REGISTRY \"ISO10646\"\n" +
		"CHARSET_ENCODING \"1\"\nENDPROPERTIES\nSTARTCHAR A\nENCODING 65\nDWIDTH 8 0\nBBX 1 1 0 0\nBITMAP\n80\n" +
		"BBX 300 300 0 0\nENDCHAR\nENDFONT\n"))
	fuzzStrike(f, parseBDF, "tiny8.bdf", "tiny16.bdf")
}
func FuzzPCF(f *testing.F) { fuzzStrike(f, parsePCF, "tiny16.pcf.gz") }
func FuzzOTB(f *testing.F) {
	data, err := colorStrikeOTB()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data)
	fuzzStrike(f, parseOTB, "tiny.otb")
}

func FuzzPSF(f *testing.F) {
	f.Add([]byte{0x36, 0x04, 0x02, 0x02, 0xff, 0x00})
	f.Fuzz(func(t *testing.T, data []byte) {
		if face, err := parsePSF(data); err == nil {
			face.glyph('A')
		}
	})
}

func FuzzHex(f *testing.F) {
	f.Add([]byte("0041:00000000183C66C3C3FFC3C3C3C30000\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if face, err := parseHex(data); err == nil {
			face.glyph('A')
		}
	})
}
