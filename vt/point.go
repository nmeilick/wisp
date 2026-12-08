package vt

import "github.com/nmeilick/wisp/vt/internal/abi"

// Point is a cell position in one of the coordinate spaces: the active area
// (where the cursor moves), the viewport (what is visible), the whole screen
// including scrollback, or the scrollback history alone.
type Point struct {
	Space Space
	X     uint16 // column, from 0
	Y     uint32 // row, from 0; may exceed the screen height for SpaceScreen and SpaceHistory
}

func putPoint(in *abi.Instance, p int32, pt Point) {
	in.PutI32(p+offPointTag, int32(pt.Space))
	c := p + offPointValue + offPointValueCoordinate
	in.PutU16(c+offPointCoordinateX, pt.X)
	in.PutU32(c+offPointCoordinateY, pt.Y)
}

func readCoord(in *abi.Instance, p int32, space Space) Point {
	return Point{Space: space, X: in.U16(p + offPointCoordinateX), Y: in.U32(p + offPointCoordinateY)}
}
