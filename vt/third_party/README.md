# Third-party notices

The terminal engine in `internal/engine` is a machine translation to Go of libghostty-vt, built from Ghostty's sources with
the Zig compiler and its standard library, and with the uucode Unicode tables. The translated code carries their licenses:

- Ghostty (libghostty-vt): `LICENSE-ghostty`
- Zig standard library: `LICENSE-zig`
- uucode: `LICENSE-uucode.md`, and the two licenses it refers to as `./licenses`: Bjoern Hoehrmann's UTF-8 decoder
  (`LICENSE-uucode-Bjoern_Hoehrmann`, MIT) and the Unicode License V3 of the Unicode Character Database its tables
  come from (`LICENSE-uucode-unicode`). Both are copied from uucode's `licenses` directory at the commit Ghostty uses.

Ghostty, Zig, uucode, and the decoder are under MIT licenses. Programs that ship wisp's terminal engine must include
these notices.
