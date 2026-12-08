package holder

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func testState(header, host, ring string) []byte {
	b := append([]byte(stateMagic), stateVersion)
	b = binary.AppendUvarint(b, uint64(len(header)))
	return append(append(append(b, header...), host...), ring...)
}

func TestStateRingSizeIsBounded(t *testing.T) {
	for _, n := range []string{"1099511627776", "-1"} {
		sh, _, _, err := decodeState(testState(`{"params":{"ring_bytes":`+n+`},"ring_end":1,"ring_len":1}`, "", "x"))
		if err != nil || sh.Params.RingBytes < 0 || sh.Params.RingBytes > MaxRingBytes {
			t.Fatalf("ring_bytes %s: decoded %d, %v", n, sh.Params.RingBytes, err)
		}
	}
}

func TestStateTransfersAreBounded(t *testing.T) {
	var buf bytes.Buffer
	if err := collectState(&buf, []byte("abcd"), 6); err != nil {
		t.Fatal(err)
	}
	if err := collectState(&buf, []byte("efg"), 6); !errors.Is(err, errDamaged) || buf.Len() != 4 {
		t.Fatalf("collecting past the limit: %v, %d bytes held", err, buf.Len())
	}
}

// FuzzDecodeState decodes a holder's upgrade state as a new image does, and rebuilds its output ring.
func FuzzDecodeState(f *testing.F) {
	state := testState
	f.Add(state(`{"params":{"id":"_saaaaaaaaaaaaaaab","spec":{"argv":["sh"]},"dir":"/tmp/x","ring_bytes":8},`+
		`"started":"2026-01-01T00:00:00Z","epoch":3,"out_acked":2,"ev_acked":1,"journal_base":1,`+
		`"journal":[{"n":1,"kind":"x"}],"ring_end":12,"ring_len":5,"host_len":3}`, "abc", "hello"))
	f.Add(state(`{"ring_end":0,"ring_len":0,"host_len":0,"exit":{"code":1},"lock":{"kind":"session","tokens":[]}}`, "", ""))
	f.Fuzz(func(t *testing.T, data []byte) {
		sh, host, ring, err := decodeState(data)
		if err != nil {
			return
		}
		if len(host) != sh.HostLen || len(ring) != sh.RingLen {
			t.Fatalf("host %d and ring %d bytes, header says %d and %d", len(host), len(ring), sh.HostLen, sh.RingLen)
		}
		r := RestoreRing(sh.Params.RingBytes, sh.RingEnd, ring)
		if r.End() != sh.RingEnd {
			t.Fatalf("ring ends at %d, want %d", r.End(), sh.RingEnd)
		}
	})
}
