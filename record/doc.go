// Package record writes, reads, and plays session recordings.
//
// # Formats
//
// Cast is asciicast v2, the format asciinema plays. The first line is the header
// ({"version":2,"width":W,"height":H,"timestamp":T,"env":{"TERM":"xterm-256color"}}), and every further line is an
// event [seconds, code, data] with six decimals: "o" output, "i" typed input (only when the recording asks for
// input), "r" a size change ("COLSxROWS"), and "m" a marker (client and program marks, and the marks of typed lines
// below). Bytes that are not valid UTF-8 become U+FFFD; a character split across two reads is written whole. Modes and
// command boundaries have no cast event.
//
// Trace is wisp's own format, one JSON object per line, with everything a live recording stream carries, exact bytes,
// and nanosecond times. Every line has "t" (seconds since the start, nine decimals) and "ev":
//
//	start   first line: version (1), cols, rows, started (RFC 3339), name
//	o       output: data (text) or b64 (bytes that are not valid UTF-8, base64)
//	redraw  the bytes that redraw the screen after a reset: data or b64
//	reset   the terminal was reset: cols, rows, alt_screen
//	i       typed input: data or b64; mark and prompt for a marked line, sealed instead of data for a sealed one;
//	        secret:true (with prompt) in place of a dropped secret or a secret batch step
//	r       a size change: cols, rows
//	mode    terminal modes and line discipline after a change: mode (api.Mode), including hidden_input
//	m       a mark: label, source (client, program), off (output offset)
//	cmd     a shell command boundary: phase (prompt, start, end), n, line (start), exit (end), off
//	stop    last line: reason (api.RecordReason), and code, signal, ended_by when the program ended
//
// Readers skip events and members they do not know. Absent members are zero.
//
// # Typed lines and secrets
//
// The recorder groups typed input into lines and records every key, unless the spec's secrets mode says otherwise for
// a suspected secret: a line typed while the terminal hid input, or one that ended without echo at a prompt the
// prompt pattern (api.DefaultSecretPrompt) matches. Other lines that ended while the program printed nothing are
// marked unechoed. A marked line is one input event at the time of its first key:
//
//	                 trace "i" members                     cast events
//	secret           data, mark "secret", prompt           ["m", "secret: PROMPT"], ["i", DATA]
//	sealed secret    mark "secret", prompt, sealed (b64)   ["m", "secret sealed: PROMPT BASE64"]
//	unechoed line    data, mark "unechoed"                 ["m", "unechoed"], ["i", DATA]
//	dropped secret   secret true, prompt                   ["m", "secret input: PROMPT"]
//
// A sealed line is an HPKE message (RFC 9180; DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305, info "wisp
// recording secret v1") to the spec's seal key; [NewSealKeys] makes a key pair and [Typed] lists a recording's input,
// masking secrets unless revealed and opening sealed ones with the private key.
//
// Config.Policy is the server's floor (api.RecordPolicy): Start fills in its mode, key, and input and refuses specs
// below it. [Filter] applies the same line rules to a live recording stream, so a sealed line crosses the network only
// encrypted.
//
// [NewCast] and [NewTrace] are the encoders, [NewCastReader] and [NewTraceReader] the decoders. Decoders accept lines
// up to 16 MiB and report a last line cut off mid-write as [ErrTruncated].
//
// # Recorder: what a session calls
//
// A session owns one [Recorder] for its lifetime and maps its API onto it:
//
//	New(Config{Dir, Base, Limits, MaxBytes, Logger, Clock, OnSegment, OnEnd})
//	Start(spec, StartOptions{Cols, Rows, Name, AllowOutside, ...})  PUT recording, or Spec.Record before the first byte
//	Feed(frame)       every frame of the session's ordered stream, in order
//	Rotate()          POST recording/rotate
//	Stop(reason)      DELETE recording (api.RecordRequest), an Until condition held (api.RecordMet),
//	                  the session went away without an exit frame (api.RecordEnded)
//	Status()          GET recording; Active() for a cheap check
//
// Feed takes the same frames a live recording stream carries, in the same order: api.Output, api.Redraw, api.Reset,
// api.Input (what was typed, without secret batch steps), [Secret] (in place of a secret batch step), api.Resized,
// api.Mode, api.Marked (client marks, program marks, and alert hits a session wants marked), api.CommandMark, and
// api.Exited, which ends the recording with reason ended. Frames without a time are stamped when they arrive. The
// recorder decides per format what it keeps: casts keep input only with spec.Input, and typed lines are marked,
// sealed, or dropped as above unless spec.Passwords is set. Config.CursorLine gives it the prompt a line answers.
// To start a recording with the current screen, feed an api.Reset and api.Redraw right after Start. A mark request
// (POST recording/mark) answers no_recording when Active is false and otherwise places a mark into the timeline,
// which reaches the recorder as an api.Marked frame.
//
// The session evaluates spec.Until itself and calls Stop(api.RecordMet). The recorder enforces spec.Max,
// spec.RotateBytes, StartOptions.RotateEvery, and Config.MaxBytes, and reports such ends, write failures, and exits
// through OnEnd; every completed segment goes to OnSegment, for the session's recording event. Callbacks run without
// the recorder's lock held.
//
// # Files and paths
//
// A recording without a path goes into Config.Dir as Base-N.cast or Base-N.trace, N the first free number. A path
// inside Config.Dir is allowed; any other path needs StartOptions.AllowOutside, which the caller sets only for
// clients that hold the record.file action. Files are opened through an os.Root of their directory, so neither ".."
// nor a symbolic link leads one elsewhere; an existing file at a chosen path is replaced only when it is a regular
// file of the user's. Rotation continues in stem-2.ext, stem-3.ext, and so on beside the first file, never
// overwriting one. Files are readable only by the user: mode 0600 on Unix, and on Windows an access list for the
// user, SYSTEM, and administrators.
//
// # Play
//
// [Play] writes a cast or a trace to a terminal with its timing and controls: a speed, an idle cap, a start at
// a mark or a time, pause, and skip. It removes sequences a foreign recording could abuse unless
// PlayOptions.Raw is set. [Marks] lists a recording's marks.
package record
