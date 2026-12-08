package record

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
)

// MaskText stands for the text of a secret line a player does not reveal.
const MaskText = "●●●●"

// TypedOptions control [Typed].
type TypedOptions struct {
	// Reveal shows the text of lines marked as secrets; without it their text is masked.
	Reveal bool
	// Key opens sealed lines, which also reveals them; without it they stay masked.
	Key *Unsealer
}

// TypedEntry is one input event of a recording.
type TypedEntry struct {
	At time.Duration
	// Data is what was typed; nil when Masked or Dropped.
	Data []byte
	// Mark is MarkSecret, MarkUnechoed, or empty.
	Mark string
	// Prompt is the prompt a secret line answered.
	Prompt string
	// Masked reports a secret whose text is not shown: not revealed, or sealed without the key to open it.
	Masked bool
	// Sealed reports a line the recording holds encrypted.
	Sealed bool
	// Dropped reports input the recording left out: a secret in the drop mode, or a secret batch step.
	Dropped bool
	// Unopened reports a sealed line the given key does not open.
	Unopened bool
}

// Typed lists the input events of an asciicast v2 recording or a trace, in order, with their marks. Secret lines
// are masked unless o.Reveal is set; sealed lines open only with o.Key.
func Typed(r io.Reader, o TypedOptions) ([]TypedEntry, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxPlayBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPlayBytes {
		return nil, fmt.Errorf("record: recording is larger than %d bytes", MaxPlayBytes)
	}
	var out []TypedEntry
	add := func(e TypedEntry, sealed []byte) {
		switch {
		case e.Sealed && o.Key != nil:
			if plain, err := o.Key.Open(sealed); err == nil {
				e.Data = plain
			} else {
				e.Masked, e.Unopened = true, true
			}
		case e.Sealed || e.Mark == MarkSecret && !o.Reveal:
			e.Data, e.Masked = nil, true
		}
		out = append(out, e)
	}
	if cr, cerr := NewCastReader(bytes.NewReader(data)); cerr == nil {
		var next *TypedEntry // the mark a marker gave the next input event
		for {
			ev, err := cr.Next()
			if err == io.EOF || errors.Is(err, ErrTruncated) {
				return out, nil
			}
			if err != nil {
				return nil, err
			}
			if ev.Code != CodeInput {
				next = nil // a marker covers only the input event right after it
			}
			switch ev.Code {
			case CodeMarker:
				label := ev.Data
				switch {
				case strings.HasPrefix(label, SealedMarkPrefix):
					prompt, b64 := splitSealed(label)
					if sealed, err := base64.StdEncoding.DecodeString(b64); err == nil {
						add(TypedEntry{At: ev.Time, Mark: MarkSecret, Prompt: prompt, Sealed: true}, sealed)
					}
				case strings.HasPrefix(label, SecretMarkPrefix):
					next = &TypedEntry{Mark: MarkSecret, Prompt: strings.TrimPrefix(label, SecretMarkPrefix)}
				case label == UnechoedMarkLabel:
					next = &TypedEntry{Mark: MarkUnechoed}
				case label == SecretLabel || strings.HasPrefix(label, SecretLabel+": "):
					out = append(out, TypedEntry{At: ev.Time, Dropped: true, Prompt: strings.TrimPrefix(strings.TrimPrefix(label, SecretLabel), ": ")})
				}
			case CodeInput:
				e := TypedEntry{At: ev.Time, Data: []byte(ev.Data)}
				if next != nil {
					e.Mark, e.Prompt = next.Mark, next.Prompt
				}
				next = nil
				add(e, nil)
			}
		}
	} else if tr, terr := NewTraceReader(bytes.NewReader(data)); terr == nil {
		for {
			ev, err := tr.Next()
			if err == io.EOF || errors.Is(err, ErrTruncated) {
				return out, nil
			}
			if err != nil {
				return nil, err
			}
			var e TypedEntry
			var sealed []byte
			switch f := ev.Frame.(type) {
			case api.Input:
				e = TypedEntry{Data: f.Data}
			case TypedLine:
				e = TypedEntry{Data: f.Data, Mark: f.Mark, Prompt: f.Prompt, Sealed: f.Sealed != nil}
				sealed = f.Sealed
			case Secret:
				e = TypedEntry{Dropped: true, Prompt: f.Prompt}
			default:
				continue
			}
			e.At = ev.At
			add(e, sealed)
		}
	} else {
		return nil, fmt.Errorf("record: neither an asciicast v2 recording (%v) nor a trace (%v)", cerr, terr)
	}
}

// splitSealed splits a sealed marker's label into the prompt and the base64 message, its last word.
func splitSealed(label string) (prompt, b64 string) {
	rest := strings.TrimPrefix(label, SealedMarkPrefix)
	if i := strings.LastIndexByte(rest, ' '); i >= 0 {
		return rest[:i], rest[i+1:]
	}
	return "", rest
}
