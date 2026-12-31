const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/';

export function decode(value) {
  const length = value.endsWith('==') ? 2 : value.endsWith('=') ? 1 : 0;
  const bytes = new Uint8Array(value.length / 4 * 3 - length);
  let bits = 0, pending = 0, offset = 0;
  for (let i = 0; i < value.length - length; i++) {
    const n = alphabet.indexOf(value[i]);
    if (n < 0) throw new Error('Invalid binary content');
    bits = (bits << 6) | n;
    pending += 6;
    if (pending >= 8) bytes[offset++] = bits >> (pending -= 8);
  }
  return bytes;
}

export function encoder() {
  let bits = 0, pending = 0, text = '';
  return {
    append(bytes) {
      for (const byte of bytes) {
        bits = (bits << 8) | byte;
        pending += 8;
        while (pending >= 6) text += alphabet[(bits >> (pending -= 6)) & 63];
      }
    },
    finish() {
      if (!pending) return text;
      return text + alphabet[(bits << (6 - pending)) & 63] + (pending === 2 ? '==' : '=');
    },
  };
}

export function encode(bytes) {
  const content = encoder();
  content.append(bytes);
  return content.finish();
}

export const utf8Buffer = Object.freeze({
  from(text, encoding = 'utf8') {
    if (encoding === 'base64url') {
      const raw = text.split('=', 1)[0].replace(/[^A-Za-z0-9+/_-]/g, '').replaceAll('-', '+').replaceAll('_', '/');
      const padded = raw.slice(0, raw.length % 4 === 1 ? -1 : undefined);
      const bytes = decode(padded.padEnd(Math.ceil(padded.length / 4) * 4, '='));
      return { toString(format) {
        if (format !== 'utf8') throw new TypeError('Expected UTF-8 output');
        return new TextDecoder().decode(bytes);
      } };
    }
    if (encoding !== 'utf8') throw new TypeError('Expected UTF-8 input');
    const bytes = new TextEncoder().encode(text);
    return { toString(format) {
      if (format !== 'base64url') throw new TypeError('Expected base64url output');
      return encode(bytes).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
    } };
  },
});
