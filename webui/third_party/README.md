# Third-party notices

The web dashboard in `dist/`, which the `webui` package embeds in the binary, bundles:

- xterm.js (`@xterm/xterm` 6.0.0 and `@xterm/headless` 6.0.0, MIT): `LICENSE-xterm.js`. `@xterm/headless` ships without a
  license file of its own; it is built from the same repository under the same license.
- `@xterm/addon-fit` 0.11.0 (MIT): `LICENSE-xterm-addon-fit`
- IBM Plex Sans, as packaged by `@fontsource/ibm-plex-sans` 5.3.0 (SIL Open Font License 1.1): `LICENSE-ibm-plex-sans`
- JetBrains Mono, as packaged by `@fontsource/jetbrains-mono` 5.3.0 (SIL Open Font License 1.1): `LICENSE-jetbrains-mono`

The files are copied from the npm packages at the versions in `frontend/package-lock.json`. Update them when those
versions change.
