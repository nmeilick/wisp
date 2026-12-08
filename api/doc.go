// Package api holds the types every wisp component shares: session specs, the sectioned session object, screen views,
// conditions, input batches, stream frames, events, errors, roles, actions, and principals.
//
// The Go types are the source of truth for the wire format described in docs/api.md. They follow these rules:
//
//   - Every zero value means "the default", so an empty request is valid wherever the defaults make sense.
//   - Requests decode strictly ([Decode]): unknown members, duplicate names, and invalid UTF-8 fail with the
//     offending field's dotted path in [Error.Field]. Responses and server frames only gain fields over time, and
//     clients ignore what they do not know ([DecodeLenient]).
//   - Identities are strings everywhere ([ID]); per-session counters (seqs, offsets, record numbers) are integers.
//   - Durations travel as integer milliseconds in members named with an "_ms" suffix ([Duration]); points in time
//     travel as RFC 3339 strings.
//   - Validation lives on the types themselves (Validate methods taking [Limits]), so every layer that accepts a
//     request enforces the same rules.
//
// The package depends on the standard library only.
package api
