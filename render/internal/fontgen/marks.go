package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const maxCP = 0x10FFFF

// marks writes assets/marks.bin, the combining-mark tables, from the Unicode character database:
//
//	uint32 run count, then runs of 8 bytes: first and last code point (uint24 each), canonical combining class (uint8),
//	and whether they are marks drawn over a base (uint8: Mn and Me, less the default ignorable code points);
//	uint32 pair count, then primary composites of 9 bytes: first, second, composite (uint24 each).
//
// Runs ascend; code points in none have class 0 and are no marks. Pairs ascend by first, then second. All integers are
// little-endian.
func (g *gen) marks() error {
	data, err := g.fetch("UnicodeData.txt")
	if err != nil {
		return err
	}
	exclusions, err := g.fetch("CompositionExclusions.txt")
	if err != nil {
		return err
	}
	derived, err := g.fetch("DerivedCoreProperties.txt")
	if err != nil {
		return err
	}
	ccc := make([]uint8, maxCP+1)
	mark := make([]bool, maxCP+1)
	type decomposition struct{ cp, first, second rune }
	var pairs []decomposition
	for n, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, ";")
		if len(f) < 6 {
			return fmt.Errorf("UnicodeData.txt line %d: short", n+1)
		}
		cp, err := parseCP(f[0])
		if err != nil {
			return err
		}
		c, err := strconv.ParseUint(f[3], 10, 8)
		if err != nil {
			return fmt.Errorf("UnicodeData.txt line %d: %w", n+1, err)
		}
		ccc[cp] = uint8(c)
		if f[2] == "Mn" || f[2] == "Me" {
			mark[cp] = true
		}
		dec := f[5]
		// Compatibility mappings, tagged <...>, do not compose.
		if dec == "" || dec[0] == '<' {
			continue
		}
		parts := strings.Fields(dec)
		// Singletons never compose.
		if len(parts) < 2 {
			continue
		}
		if len(parts) > 2 {
			return fmt.Errorf("UnicodeData.txt line %d: a canonical mapping of more than two", n+1)
		}
		first, err1 := parseCP(parts[0])
		second, err2 := parseCP(parts[1])
		if err1 != nil || err2 != nil {
			return fmt.Errorf("UnicodeData.txt line %d: bad decomposition", n+1)
		}
		pairs = append(pairs, decomposition{cp, first, second})
	}
	excluded := make([]bool, maxCP+1)
	if err := listed(string(exclusions), "", excluded); err != nil {
		return err
	}
	ignorable := make([]bool, maxCP+1)
	if err := listed(string(derived), "Default_Ignorable_Code_Point", ignorable); err != nil {
		return err
	}
	isMark := func(cp int) bool { return mark[cp] && !ignorable[cp] }

	var runs bytes.Buffer
	nruns := 0
	for cp := 0; cp <= maxCP; {
		if ccc[cp] == 0 && !isMark(cp) {
			cp++
			continue
		}
		last := cp
		for last < maxCP && ccc[last+1] == ccc[cp] && isMark(last+1) == isMark(cp) {
			last++
		}
		put24(&runs, rune(cp))
		put24(&runs, rune(last))
		runs.WriteByte(ccc[cp])
		if isMark(cp) {
			runs.WriteByte(1)
		} else {
			runs.WriteByte(0)
		}
		nruns++
		cp = last + 1
	}
	slices.SortFunc(pairs, func(x, y decomposition) int {
		if x.first != y.first {
			return int(x.first - y.first)
		}
		return int(x.second - y.second)
	})
	var comp bytes.Buffer
	npairs := 0
	for _, p := range pairs {
		// Full composition exclusion: listed, or a non-starter decomposition.
		if excluded[p.cp] || ccc[p.cp] != 0 || ccc[p.first] != 0 {
			continue
		}
		put24(&comp, p.first)
		put24(&comp, p.second)
		put24(&comp, p.cp)
		npairs++
	}
	var out bytes.Buffer
	binary.Write(&out, binary.LittleEndian, uint32(nruns))
	out.Write(runs.Bytes())
	binary.Write(&out, binary.LittleEndian, uint32(npairs))
	out.Write(comp.Bytes())
	if err := g.write("assets/marks.bin", out.Bytes()); err != nil {
		return err
	}
	lic, err := g.fetch("unicode-license.txt")
	if err != nil {
		return err
	}
	return g.license("unicode-LICENSE.txt", lic)
}

func put24(b *bytes.Buffer, cp rune) {
	b.Write([]byte{byte(cp), byte(cp >> 8), byte(cp >> 16)})
}

func parseCP(s string) (rune, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 16, 32)
	if err != nil || v > maxCP {
		return 0, fmt.Errorf("bad code point %q", s)
	}
	return rune(v), nil
}

// listed sets the code points and ranges a UCD property file lists, those with property when it is not empty.
func listed(text, property string, set []bool) error {
	for _, raw := range strings.Split(text, "\n") {
		line, _, _ := strings.Cut(raw, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ";")
		rng := strings.TrimSpace(fields[0])
		if property != "" && (len(fields) < 2 || strings.TrimSpace(fields[1]) != property) {
			continue
		}
		lo, hi, isRange := strings.Cut(rng, "..")
		first, err := parseCP(lo)
		if err != nil {
			return err
		}
		last := first
		if isRange {
			if last, err = parseCP(hi); err != nil {
				return err
			}
		}
		for cp := first; cp <= last; cp++ {
			set[cp] = true
		}
	}
	return nil
}
