import { decode, encode } from 'nocobase-tsroutes:binary';
import { requireServiceHost, suspendConversion } from 'nocobase-tsroutes:bridge';

requireServiceHost();

function documentCall(method, input) {
  const result = __nocobaseHost('template.' + method, input);
  if (result.error) throw new Error(result.error);
  return result.value;
}

export async function readFile(path) {
  if (!path.endsWith('/templates/invoice.docx')) throw new Error('Unregistered template asset');
  return decode(documentCall('read', { name: 'invoice.docx' }));
}

// The upstream dispatcher reads the active map across awaits. Serialize only
// the XML loop so concurrent renders in one VM never see another call's map.
export class FormatterScope {
  tail = Promise.resolve();
  getStore() { return this.active; }
  run(active, render) {
    const work = this.tail.then(async () => {
      this.active = active;
      try { return await render(); }
      finally { this.active = undefined; }
    });
    this.tail = work.then(() => undefined, () => undefined);
    return work;
  }
}

const formatters = Object.create(null);
export const converter = Object.freeze({
  formatters,
  addFormatters(entries) {
    documentCall('register', { formatters: Object.keys(entries) });
    Object.assign(formatters, entries);
  },
  renderXML(source, data, { timezone }, callback) {
    let result;
    try {
      result = documentCall('xml', { source, data, timezone, formatters: Object.keys(formatters) });
      while (result.call) {
        const { name, value, number, args } = result.call;
        const input = number ? Number(number.replace('Inf', 'Infinity')) : value;
        const output = formatters[name](input, ...args);
        const id = result.id;
        result = documentCall('xml.next', typeof output === 'number' && !Number.isFinite(output)
          ? { id, number: String(output) } : { id, output });
      }
    } catch (error) {
      if (result?.call) __nocobaseHost('template.xml.cancel', { id: result.id });
      callback(error);
      return;
    }
    callback(null, result.xml);
  },
  convert(bytes, options, callback) {
    if (options.extension !== 'docx' || options.convertTo !== 'pdf') throw new Error('Unsupported conversion');
    const result = __nocobaseHost('template.convert', { document: encode(bytes) });
    if (result.error) throw new Error(result.error);
    suspendConversion(result.value, (error, reference) => {
      if (error) callback(new Error(error));
      else callback(null, reference);
    });
  },
});

globalThis.Buffer ??= Object.freeze({
  isBuffer: value => value instanceof Uint8Array,
  from: bytes => new Uint8Array(bytes),
});

globalThis.Intl ??= Object.freeze({
  NumberFormat: class {
    constructor(locale, options) {
      this.locale = locale;
      if (options.style === 'currency' && options.currency) this.currency = options.currency;
      else if (locale !== 'en-US' || options.useGrouping !== false || options.minimumFractionDigits !== 2 || options.maximumFractionDigits !== 2) throw new RangeError('Unsupported number format');
    }
    format(value) {
      if (!Number.isFinite(value)) throw new RangeError('Invalid numeric value');
      return documentCall('number', { value, locale: this.locale, currency: this.currency });
    }
  },
  DateTimeFormat: class {
    constructor(locale, { timeZone }) {
      if (locale !== 'en-US') throw new RangeError('Unsupported date locale');
      this.timezone = timeZone;
    }
    formatToParts(date) {
      const value = date.getTime();
      if (!Number.isFinite(value)) throw new RangeError('Invalid time value');
      const fields = documentCall('date', { timezone: this.timezone, value }).split(' ');
      return ['year', 'month', 'day', 'hour', 'minute', 'second'].map((type, i) => ({ type, value: fields[i] }));
    }
  },
});
