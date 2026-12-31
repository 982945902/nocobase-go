(function (parseForm, multipartBoundary) {
  'use strict';

  const NativeRequest = Request;
  const NativeResponse = Response;
  const Bytes = Uint8Array;
  const encode = TextEncoder.prototype.encode.bind(new TextEncoder());
  const decode = TextDecoder.prototype.decode.bind(new TextDecoder('utf-8', { ignoreBOM: true }));
  const decodeText = TextDecoder.prototype.decode.bind(new TextDecoder());
  const setBytes = Function.call.bind(Bytes.prototype.set);
  const typedArrayPrototype = Object.getPrototypeOf(Bytes.prototype);
  const byteLength = Function.call.bind(Object.getOwnPropertyDescriptor(typedArrayPrototype, 'byteLength').get);
  const byteOffset = Function.call.bind(Object.getOwnPropertyDescriptor(typedArrayPrototype, 'byteOffset').get);
  const bufferOf = Function.call.bind(Object.getOwnPropertyDescriptor(typedArrayPrototype, 'buffer').get);
  const adopt = Symbol();
  const objects = value => value !== null && (typeof value === 'object' || typeof value === 'function');
  function string(value) {
    if (typeof value === 'symbol') throw new TypeError('Cannot convert a Symbol value to a string');
    return String(value).toWellFormed();
  }
  function normalizeType(value) {
    const type = string(value);
    return /[^\x20-\x7e]/.test(type) ? '' : type.toLowerCase();
  }
  function join(chunks) {
    let size = 0;
    for (const chunk of chunks) size += byteLength(chunk);
    const bytes = new Bytes(size);
    let offset = 0;
    for (const chunk of chunks) {
      setBytes(bytes, chunk, offset);
      offset += byteLength(chunk);
    }
    return bytes;
  }
  const newline = /\r\n|\r|\n/g;
  let blobBytes, blobType;

  class Blob {
    #data;
    #type;
    static {
      blobBytes = value => objects(value) && #data in value ? value.#data : undefined;
      blobType = value => value.#type;
    }
    constructor(parts = [], options) {
      if (parts === adopt) {
        this.#data = options.bytes;
        this.#type = options.type;
        return;
      }
      if (!objects(parts)) throw new TypeError('Blob parts must be a sequence');
      const chunks = [];
      const endings = options?.endings === undefined ? 'transparent' : string(options.endings);
      if (endings !== 'transparent' && endings !== 'native') throw new TypeError('Invalid Blob endings');
      for (const part of parts) {
        const blob = blobBytes(part);
        if (blob) chunks.push(blob);
        // Snapshot caller-owned bytes before the iterable or a later part runs user code.
        else if (ArrayBuffer.isView(part)) chunks.push(new Bytes(new Bytes(part.buffer, part.byteOffset, part.byteLength)));
        else if (part instanceof ArrayBuffer) chunks.push(new Bytes(new Bytes(part)));
        else {
          const text = string(part);
          chunks.push(encode(endings === 'native' ? text.replace(newline, '\n') : text));
        }
      }
      this.#data = chunks.length === 1 ? chunks[0] : join(chunks);
      this.#type = normalizeType(options?.type === undefined ? '' : options.type);
    }
    get size() { return byteLength(this.#data); }
    get type() { return this.#type; }
    get [Symbol.toStringTag]() { return 'Blob'; }
    async arrayBuffer() { return bufferOf(new Bytes(this.#data)); }
    async bytes() { return new Bytes(this.#data); }
    async text() { return decodeText(this.#data); }
    stream() { return new NativeResponse(this.#data).body; }
    slice(start = 0, end = this.size, type = '') {
      const size = byteLength(this.#data);
      const relative = value => {
        const index = Math.trunc(value) || 0;
        return index < 0 ? Math.max(index + size, 0) : Math.min(index, size);
      };
      const first = relative(start);
      const last = relative(end);
      const bytes = new Bytes(bufferOf(this.#data), byteOffset(this.#data) + first, Math.max(last - first, 0));
      return new Blob(adopt, { bytes, type: normalizeType(type) });
    }
  }

  let fileName, fileLastModified;
  class File extends Blob {
    #name;
    #lastModified;
    constructor(parts, name, options) {
      if (parts === undefined || arguments.length < 2) throw new TypeError('File requires parts and a name');
      super(parts, options);
      this.#name = string(name);
      const modified = options?.lastModified;
      const timestamp = modified === undefined ? Date.now() : +modified;
      this.#lastModified = Number.isFinite(timestamp) ? Math.trunc(timestamp) || 0 : 0;
    }
    get name() { return this.#name; }
    get lastModified() { return this.#lastModified; }
    get webkitRelativePath() { return ''; }
    get [Symbol.toStringTag]() { return 'File'; }
    static {
      fileName = value => #name in value ? value.#name : undefined;
      fileLastModified = value => value.#lastModified;
    }
  }

  let formEntries;
  function formValue(value, filename) {
    const bytes = blobBytes(value);
    if (!bytes) return string(value);
    const name = fileName(value);
    if (filename === undefined && name !== undefined) return value;
    return new File(adopt, filename === undefined ? 'blob' : filename, {
      bytes, type: blobType(value), lastModified: name === undefined ? Date.now() : fileLastModified(value),
    });
  }

  class FormData {
    #entries = [];
    static { formEntries = value => objects(value) && #entries in value ? value.#entries : undefined; }
    constructor() {
      if (arguments[0] !== undefined) throw new TypeError('FormData constructor requires an HTML form');
    }
    append(name, value, filename) {
      if (arguments.length < 2) throw new TypeError('FormData.append requires a name and value');
      if (arguments.length > 2 && !blobBytes(value)) throw new TypeError('Filename requires a Blob');
      this.#entries.push([string(name), formValue(value, arguments.length > 2 ? string(filename) : undefined)]);
    }
    set(name, value, filename) {
      if (arguments.length < 2) throw new TypeError('FormData.set requires a name and value');
      if (arguments.length > 2 && !blobBytes(value)) throw new TypeError('Filename requires a Blob');
      name = string(name);
      value = formValue(value, arguments.length > 2 ? string(filename) : undefined);
      const first = this.#entries.findIndex(entry => entry[0] === name);
      if (first < 0) this.#entries.push([name, value]);
      else {
        this.#entries[first][1] = value;
        this.#entries = this.#entries.filter((entry, index) => index <= first || entry[0] !== name);
      }
    }
    delete(name) {
      if (!arguments.length) throw new TypeError('FormData.delete requires a name');
      name = string(name);
      this.#entries = this.#entries.filter(entry => entry[0] !== name);
    }
    get(name) {
      if (!arguments.length) throw new TypeError('FormData.get requires a name');
      name = string(name);
      return this.#entries.find(entry => entry[0] === name)?.[1] ?? null;
    }
    getAll(name) {
      if (!arguments.length) throw new TypeError('FormData.getAll requires a name');
      name = string(name);
      return this.#entries.filter(entry => entry[0] === name).map(entry => entry[1]);
    }
    has(name) {
      if (!arguments.length) throw new TypeError('FormData.has requires a name');
      name = string(name);
      return this.#entries.some(entry => entry[0] === name);
    }
    *entries() {
      for (let i = 0; i < this.#entries.length; i++) {
        const [name, value] = this.#entries[i];
        yield [name, value];
      }
    }
    *keys() { for (const [name] of this) yield name; }
    *values() { for (const [, value] of this) yield value; }
    forEach(callback, thisArg) {
      if (typeof callback !== 'function') throw new TypeError('Expected a callback function');
      for (let i = 0; i < this.#entries.length; i++) {
        const [name, value] = this.#entries[i];
        Reflect.apply(callback, thisArg, [value, name, this]);
      }
    }
    get [Symbol.toStringTag]() { return 'FormData'; }
  }
  Object.defineProperty(FormData.prototype, Symbol.iterator, {
    value: FormData.prototype.entries, writable: true, configurable: true,
  });

  const crlf = text => text.replace(newline, '\r\n');
  const escapeName = name => name.replace(/[\r\n"]/g, char => ({ '\r': '%0D', '\n': '%0A', '"': '%22' })[char]);
  function extract(value) {
    const bytes = blobBytes(value);
    if (bytes) return { bytes, type: blobType(value) };
    const entries = formEntries(value);
    if (!entries) return undefined;
    const boundary = multipartBoundary();
    const chunks = [];
    for (const [name, value] of entries) {
      const disposition = `--${boundary}\r\nContent-Disposition: form-data; name="${escapeName(crlf(name))}"`;
      if (typeof value === 'string') {
        chunks.push(encode(`${disposition}\r\n\r\n${crlf(value)}\r\n`));
      } else {
        const filename = escapeName(fileName(value));
        const type = blobType(value) || 'application/octet-stream';
        chunks.push(encode(`${disposition}; filename="${filename}"\r\nContent-Type: ${type}\r\n\r\n`), blobBytes(value), encode('\r\n'));
      }
    }
    chunks.push(encode(`--${boundary}--\r\n`));
    return { bytes: join(chunks), type: `multipart/form-data; boundary=${boundary}` };
  }

  function extendBody(ctor) {
    const read = Function.call.bind(ctor.prototype.arrayBuffer);
    const headers = Function.call.bind(Object.getOwnPropertyDescriptor(ctor.prototype, 'headers').get);
    async function blob() {
      const data = await read(this);
      return new Blob(adopt, { bytes: new Bytes(data), type: normalizeType(headers(this).get('content-type') ?? '') });
    }
    async function formData() {
      const data = await read(this);
      const form = new FormData();
      const entries = formEntries(form);
      parseForm(data, headers(this).get('content-type') ?? '', (name, filename, type, bytes) => {
        const key = typeof name === 'string' ? name : decode(name);
        const value = filename === null ? decode(bytes) : new File(adopt, filename, { bytes, type: normalizeType(type) });
        entries.push([key, value]);
      });
      return form;
    }
    Object.defineProperties(ctor.prototype, {
      blob: { value: blob, configurable: true, writable: true },
      formData: { value: formData, configurable: true, writable: true },
    });
  }

  function setType(result, body) {
    if (body?.type && !result.headers.has('content-type')) result.headers.set('content-type', body.type);
    return result;
  }
  extendBody(NativeRequest);
  extendBody(NativeResponse);
  const RequestWithForms = new Proxy(NativeRequest, {
    construct(target, args, newTarget) {
      const init = args[1];
      if (!objects(init)) return Reflect.construct(target, args, newTarget);
      let body;
      args[1] = new Proxy({}, {
        get(_, key) {
          const value = Reflect.get(init, key);
          if (key !== 'body') return value;
          body = extract(value);
          return body?.bytes ?? value;
        },
      });
      return setType(Reflect.construct(target, args, newTarget), body);
    },
  });
  const ResponseWithForms = new Proxy(NativeResponse, {
    construct(target, args, newTarget) {
      const body = extract(args[0]);
      if (body) args[0] = body.bytes;
      return setType(Reflect.construct(target, args, newTarget), body);
    },
  });

  Object.defineProperty(NativeRequest.prototype, 'constructor', { value: RequestWithForms });
  Object.defineProperty(NativeResponse.prototype, 'constructor', { value: ResponseWithForms });
  Object.assign(globalThis, { Request: RequestWithForms, Response: ResponseWithForms });
  for (const ctor of [Blob, File, FormData]) {
    Object.defineProperty(globalThis, ctor.name, { value: ctor, configurable: true, writable: true });
  }
});
