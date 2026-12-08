# webui

A browser dashboard for the sessions of a wisp server. The page shows every running session as a live terminal
preview. Taking a session over opens a browser window with a full terminal; closing that window or pressing **Dock**
returns the session to its preview.

The Go package serves the built pages from `dist/`, which is committed and embedded with `//go:embed`, so building a
program that imports `webui` needs no Node. The pages call the wire API (docs/api.md) at relative paths, so they must
share an origin with an `httpapi` handler:

```go
mux := http.NewServeMux()
webui.Mount(mux, apiHandler, webui.Options{}) // /v1 and below go to apiHandler, everything else to the pages
```

## Using it

Click a preview, or its **Take over** button, to open the session window. The window takes the writer role when it is
free. If another client is typing, the window stays read-only until you press **Take control**, which takes the role
over. **Release** gives the writer role back; **Dock**, `Ctrl+Shift+D`, or closing the window returns the session to
the dashboard, and the server restores the terminal size the session had before the window resized it.

The grid sorts by name by default; the sort menu also offers recent activity (sessions that need attention first),
newest, and session number. `Ctrl+K` focuses the filter.

### Keys on a phone

The session window has a **Keys** button. On touch devices the key bar starts visible; on a desktop it starts hidden
and the button toggles it. The main row has the keys phone keyboards lack: Esc, Tab, Ctrl, Alt, arrow keys, PgUp and
PgDn, and **⋯** for more.

Ctrl and Alt are sticky: tap one, then type a key on the phone keyboard or tap a key in the bar. The next key goes with
that modifier and the button releases. Tap both for Ctrl+Alt. The **⋯** sheet holds Home, End, Insert, Delete, Tab,
Enter, Backspace, Space, F1 to F12, and common shortcuts such as Ctrl+C, Ctrl+D, and Ctrl+L. Keys follow the
terminal's cursor key mode, so arrows and function keys keep working in full-screen programs.

## How it works

- The session list follows the events stream (`WS /v1/events`) and resumes it from its last cursor after a dropped
  connection. A server without the `events` feature is polled every two seconds.
- Previews are `preview` attach streams: they do not count as viewers for idle limits and cannot type. A preview
  attaches only while its card is on screen.
- A session window attaches as a viewer and sends `acquire` for the writer role (with `force` for **Take control**)
  and `release` to give it back. It follows the session's title and directory through an events stream filtered to
  that session, and acknowledges bells, notifications, and alert hits while it is visible.
- After a dropped connection both kinds of attach stream reconnect on their own and resume (`from`) at the raw output
  offset the last applied output frame carried (or the reset's offset), so the server sends only the missing output,
  or a fresh reset when it no longer holds it. A manual reconnect asks for a fresh reset.
- The session window attaches with `respawn`, so it stays open when the program ends and picks the program up again
  if it is started again in the session.
- The full terminal is xterm.js; previews draw a headless xterm.js screen into a small canvas.

## Security

- Every check that protects sessions happens in the API handler: Host and Origin headers, tokens, and roles. Give
  `webui.Options.AllowedHosts` the same list as `httpapi.Options.AllowedHosts`.
- When the API answers 401, the dashboard asks for an access token. The token stays in the tab's session storage
  (windows opened from the dashboard inherit it) and travels as `Authorization: Bearer` on requests and in
  `Sec-WebSocket-Protocol` on streams, never in a URL. The browser login of the web command (package netserve) leaves
  its login credential under the same storage key (`wisp-web-token`), so the pages send it the same way; no cookie
  is involved. Browsers can send only tokens made of HTTP token characters in
  that header, which every token wisp generates is.
- Responses carry a Content-Security-Policy without `'unsafe-inline'` or `'unsafe-eval'` (scripts, styles, fonts,
  and connections only from the page's origin; `frame-ancestors 'none'`), `Referrer-Policy: no-referrer`,
  `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, and same-origin opener and resource policies.
  xterm.js creates `<style>` elements at run time; each page load gets a fresh nonce for them, which
  `frontend/src/csp.ts` attaches. That module also turns style attributes set from script into CSSOM writes, which the
  policy allows.
- The terminal never answers terminal queries (device attributes, cursor reports, colors) on its own, so nothing is
  typed into a session that the person did not type.

## Building

The frontend is TypeScript with Vite and xterm.js 6 in `frontend/`. Rebuild `dist/` after changing it, and commit the
result:

```sh
make web    # npm ci, npm run check (TypeScript), npm run build into webui/dist
```

The build is reproducible: the same `package-lock.json` gives byte-identical files. Only the woff2 files of the Latin
font subsets are bundled.

For frontend work, serve the API and `webui.Mount` from a program on a loopback port, then run the Vite dev server,
which proxies `/v1` (including streams) to it:

```sh
cd webui/frontend
WEBUI_BACKEND=http://127.0.0.1:7681 npm run dev
```
