import { string } from 'yup';

// Keep international dot-atoms and quoted local parts supported by Berry before
// Yup switched its email rule to HTML's ASCII pattern. The API remains authoritative.
const atom = /^[a-z\d!#$%&'*+/=?^_{|}~\x60\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef-]+$/i;
const quoted = /^"(?:[\t\x20-\x21\x23-\x5b\x5d-\x7e\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef]|\\[\t\x20-\x7e\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef])*"$/;
const label = /^[a-z\d\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef](?:[a-z\d_~\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef-]*[a-z\d\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef])?$/i;
const tld = /^[a-z\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef](?:[a-z\d_~\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef-]*[a-z\u00a0-\ud7ff\uf900-\ufdcf\ufdf0-\uffef])?$/i;

export function isEmailAddress(value) {
  const at = value.lastIndexOf('@');
  if (at <= 0 || /[\r\n]/.test(value)) return false;
  const local = value.slice(0, at);
  const domain = value.slice(at + 1).split('.');
  return domain.length > 1 && tld.test(domain.pop()) && domain.every((part) => label.test(part))
    && (quoted.test(local) || local.split('.').every((part) => atom.test(part)));
}

export function emailField(message) {
  return string().test('berry-email', message, (value) => !value || isEmailAddress(value));
}
