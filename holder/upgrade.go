package holder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
)

// The state a holder carries across a self-upgrade: the magic "WHST", a version byte, the header's length as a
// uvarint, the header as JSON, the host's own state, and the raw output ring.
const (
	stateMagic   = "WHST"
	stateVersion = 1
)

// restoreWait is how long a new image waits for a manager to bring its state back before it restores without it.
const restoreWait = 30 * time.Second

// savedHolder is the header of a holder's upgrade state.
type savedHolder struct {
	Params   Params    `json:"params"`
	Version  string    `json:"version,omitzero"`
	Upgrades int       `json:"upgrades,omitzero"`
	Started  time.Time `json:"started"`

	Epoch       uint64        `json:"epoch"`
	OutAcked    uint64        `json:"out_acked"`
	EvAcked     uint64        `json:"ev_acked"`
	JournalBase uint64        `json:"journal_base"`
	Journal     []proto.Event `json:"journal,omitzero"`
	Exit        *proto.Exit   `json:"exit,omitzero"`
	ExitAcked   bool          `json:"exit_acked,omitzero"`
	Ended       bool          `json:"ended,omitzero"`
	PrevCopy    string        `json:"prev_copy,omitzero"`
	Lock        *proto.Lock   `json:"lock,omitzero"`

	RingEnd uint64 `json:"ring_end"`
	RingLen int    `json:"ring_len"`
	HostLen int    `json:"host_len"`
}

// errDamaged reports upgrade state that fails validation.
var errDamaged = errors.New("holder: damaged upgrade state")

// decodeState unpacks a holder's upgrade state.
func decodeState(b []byte) (sh savedHolder, host, ring []byte, err error) {
	if len(b) < 5 || string(b[:4]) != stateMagic {
		return sh, nil, nil, fmt.Errorf("%w: no state header", errDamaged)
	}
	if b[4] != stateVersion {
		return sh, nil, nil, fmt.Errorf("%w: state version %d", errDamaged, b[4])
	}
	n, k := binary.Uvarint(b[5:])
	if k <= 0 || n > uint64(len(b)-5-k) {
		return sh, nil, nil, fmt.Errorf("%w: bad header length", errDamaged)
	}
	rest := b[5+k:]
	if err := api.DecodeLenient(rest[:n], &sh); err != nil {
		return sh, nil, nil, fmt.Errorf("%w: %v", errDamaged, err)
	}
	rest = rest[n:]
	// A holder keeps the ring size it was configured with, which NewRing bounds.
	sh.Params.RingBytes = min(max(sh.Params.RingBytes, 0), MaxRingBytes)
	if sh.HostLen < 0 || sh.RingLen < 0 || sh.HostLen+sh.RingLen != len(rest) || uint64(sh.RingLen) > sh.RingEnd {
		return sh, nil, nil, fmt.Errorf("%w: body is %d bytes, header says %d+%d", errDamaged, len(rest), sh.HostLen,
			sh.RingLen)
	}
	return sh, rest[:sh.HostLen], rest[sh.HostLen:], nil
}

// collectState adds a chunk of a state transfer to buf, refusing a transfer larger than limit (proto.MaxStateBytes),
// so a broken or hostile peer cannot exhaust memory.
func collectState(buf *bytes.Buffer, chunk []byte, limit int64) error {
	if int64(buf.Len())+int64(len(chunk)) > limit {
		return fmt.Errorf("%w: a state transfer over %d bytes", errDamaged, limit)
	}
	buf.Write(chunk)
	return nil
}

// stateSum is the checksum of a state transfer.
func stateSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// checkState is the canary's work: decode the state and let the factory restore a copy without a program.
func checkState(ctx context.Context, f Factory, state []byte) error {
	rs, ok := f.(Restorer)
	if !ok {
		return errors.New("this host cannot restore sessions")
	}
	sh, host, ring, err := decodeState(state)
	if err != nil {
		return err
	}
	p := HostParams{Params: sh.Params, Ring: RestoreRing(sh.Params.RingBytes, sh.RingEnd, ring)}
	return rs.Check(ctx, p, host)
}
