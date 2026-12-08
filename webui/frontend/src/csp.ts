// The page runs under a Content-Security-Policy without 'unsafe-inline'. xterm.js adds <style> elements and sets style
// attributes at run time, which that policy would block. This module, imported before xterm, gives every new <style>
// element the page's nonce (served in <meta property="csp-nonce">) and turns style attributes set from script into
// CSSOM writes, which the policy allows. Markup and styles from anywhere else stay blocked.

const nonce = (document.querySelector('meta[property=csp-nonce]') as HTMLMetaElement | null)?.nonce ?? '';

const createElement = Document.prototype.createElement;
Document.prototype.createElement = function (this: Document, tag: string, options?: ElementCreationOptions) {
  const el = createElement.call(this, tag, options);
  if (nonce && el instanceof HTMLStyleElement) el.nonce = nonce;
  return el;
} as typeof Document.prototype.createElement;

const setAttribute = Element.prototype.setAttribute;
Element.prototype.setAttribute = function (this: Element, name: string, value: string) {
  if (name.toLowerCase() === 'style' && (this instanceof HTMLElement || this instanceof SVGElement)) {
    this.style.cssText = value;
    return;
  }
  setAttribute.call(this, name, value);
};

export {};
