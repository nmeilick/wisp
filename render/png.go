package render

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"image"
	"io"
)

// encodePNG writes an opaque image as an 8-bit RGB PNG. Each row takes the None, Sub, or Up filter with the smallest
// sum of absolute signed bytes, preferring Up on ties: repeated terminal rows then crush to zeros. That is much faster
// than image/png's trial of all five filters and compresses terminal screens as well.
func encodePNG(w io.Writer, img *image.RGBA, level int) error {
	width, height := img.Rect.Dx(), img.Rect.Dy()
	bw := bufio.NewWriterSize(w, 64<<10)
	bw.WriteString("\x89PNG\r\n\x1a\n")
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:], uint32(width))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(height))
	ihdr[8], ihdr[9] = 8, 2 // 8 bits, RGB
	writeChunk(bw, "IHDR", ihdr[:])

	cw := &chunkWriter{w: bw}
	zw, err := zlib.NewWriterLevel(cw, level)
	if err != nil {
		return err
	}
	stride := width * 3
	rows := make([]byte, 4*(stride+1)) // previous, none, sub, up
	prev, cur := rows[:stride], rows[stride:2*stride+1]
	sub, up := rows[2*stride+1:3*stride+2], rows[3*stride+2:4*stride+3]
	clear(prev)
	for y := range height {
		src := img.Pix[y*img.Stride : y*img.Stride+width*4]
		raw := cur[1:]
		for x := range width {
			raw[3*x], raw[3*x+1], raw[3*x+2] = src[4*x], src[4*x+1], src[4*x+2]
		}
		up[0] = 2
		line := up
		sUp := 0
		for i, c := range raw {
			d := c - prev[i]
			up[i+1] = d
			sUp += absSigned(d)
		}
		// A row like the one above, as most rows of a terminal screen are, needs no other trial.
		if sUp > 0 {
			sNone, sSub := 0, 0
			for i, c := range raw {
				var left byte
				if i >= 3 {
					left = raw[i-3]
				}
				d := c - left
				sub[i+1] = d
				sNone += absSigned(c)
				sSub += absSigned(d)
			}
			switch {
			case sUp <= sSub && sUp <= sNone:
			case sSub <= sNone:
				sub[0], line = 1, sub
			default:
				cur[0], line = 0, cur
			}
		}
		if _, err := zw.Write(line); err != nil {
			return err
		}
		copy(prev, raw)
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := cw.flush(); err != nil {
		return err
	}
	writeChunk(bw, "IEND", nil)
	return bw.Flush()
}

func absSigned(b byte) int {
	if b <= 128 {
		return int(b)
	}
	return 256 - int(b)
}

func writeChunk(w *bufio.Writer, kind string, data []byte) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(data)))
	w.Write(n[:])
	w.WriteString(kind)
	w.Write(data)
	crc := crc32.NewIEEE()
	crc.Write([]byte(kind))
	crc.Write(data)
	binary.BigEndian.PutUint32(n[:], crc.Sum32())
	w.Write(n[:])
}

// chunkWriter collects compressed data into IDAT chunks of up to 256 KiB.
type chunkWriter struct {
	w   *bufio.Writer
	buf []byte
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		room := 256<<10 - len(c.buf)
		k := min(room, len(p))
		c.buf = append(c.buf, p[:k]...)
		p = p[k:]
		if len(c.buf) == 256<<10 {
			if err := c.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

// flush writes the collected data as a chunk and passes it on, so that a failed writer stops the encoding early.
func (c *chunkWriter) flush() error {
	if len(c.buf) == 0 {
		return nil
	}
	writeChunk(c.w, "IDAT", c.buf)
	c.buf = c.buf[:0]
	return c.w.Flush()
}
