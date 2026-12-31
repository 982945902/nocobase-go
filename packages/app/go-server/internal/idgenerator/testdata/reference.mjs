// Run `node --no-warnings testdata/reference.mjs > testdata/reference.json` from internal/idgenerator.
import { SnowflakeIdGenerator } from '../../../../../libs/snowflake/src/snowflake.ts';

const epoch = 1_605_024_000_000;
const clock = (value) => ({ op: 'clock', value });
const number = (repeat = 1) => ({ op: 'number', repeat });
const string = { op: 'string' };
const parse = (value) => ({ op: 'parse', value });

const cases = [
  ['default and worker layout', { workerId: 7 }, [
    clock(epoch + 100_000), number(), string, clock(epoch + 100_999), number(),
    clock(epoch + 101_000), string, parse(210173952), parse('210173953'),
  ]],
  ['max worker', { workerId: 31 }, [clock(epoch), number(), string]],
  ['seconds epoch floors', { workerId: 1, epoch: 42.999 }, [
    clock(41_999), number(), clock(42_000), number(), parse(65_536),
  ]],
  ['milliseconds epoch floors', { workerId: 0, epoch: epoch + 999 }, [
    clock(epoch), string, clock(epoch + 10_000), number(), parse('20971520'),
  ]],
  ['milliseconds threshold is strict', { workerId: 0, epoch: 1e12 }, [
    clock(1e12), number(), clock(1e15), number(), parse('0'),
  ]],
  ['just above milliseconds threshold', { workerId: 0, epoch: 1e12 + 1 }, [clock(1e12), number()]],
  ['null epoch uses default', { workerId: 0, epoch: null }, [clock(epoch), number()]],
  ['zero epoch is honored', { workerId: 0, epoch: 0 }, [clock(1_234), number()]],
  ['rollback and recovery', { workerId: 3 }, [
    clock(epoch + 5_000), number(), clock(epoch + 3_999), number(), string,
    clock(epoch + 5_999), string, clock(epoch + 6_000), number(),
  ]],
  ['invalid clocks', { workerId: 0 }, [
    clock(-1), number(), clock('NaN'), number(), clock('Infinity'), string,
    clock(epoch), number(),
  ]],
  ['exhaustion and rolled-back clock', { workerId: 31 }, [
    clock(epoch + 20_000), number(65_536), string, number(),
    clock(epoch + 19_000), number(), clock(epoch + 20_999), number(),
    clock(epoch + 21_000), string,
  ]],
  ['safe integer boundary and failed advance', { workerId: 31, epoch: 0 }, [
    clock((2 ** 32 - 1) * 1_000), number(65_536), parse(2 ** 53 - 1),
    clock(2 ** 32 * 1_000), number(),
    clock((2 ** 32 - 1) * 1_000), string,
  ]],
  ['ID conversion', { workerId: 0 }, [
    parse(''), parse('  '), parse(-1), parse(2 ** 53), parse(1.5), parse(true),
    parse('0x10000'), parse('0B10000'), parse('0O10000'), parse(' +.16e2\uFEFF'),
    parse('1e-9999'), parse('-0'), parse('1_000'), parse('-0x10000'), parse('\u00852'),
  ]],
  ...[undefined, null, '7', 1.5, -1, 32, 2 ** 53].map((workerId) => [
    `worker ${String(workerId)}`, { workerId }, [],
  ]),
  ...[-1, '1605024000'].map((epoch) => [`epoch ${epoch}`, { workerId: 0, epoch }, []]),
];

function runScenario([name, options, steps]) {
  let now = epoch;
  let generator;
  try {
    generator = new SnowflakeIdGenerator({ ...options, clock: () => now });
  } catch (error) {
    return { name, options, steps, error: error.message };
  }

  const results = [];
  for (const { op, value, repeat } of steps) {
    try {
      switch (op) {
        case 'clock':
          now = Number(value);
          break;
        case 'number': {
          let id;
          for (let i = 0; i < repeat; i++) id = generator.generate();
          results.push({ number: id });
          break;
        }
        case 'string':
          results.push({ string: generator.generateString() });
          break;
        case 'parse':
          results.push({ parts: generator.parse(value) });
          break;
      }
    } catch (error) {
      results.push({ error: error.message });
    }
  }
  return { name, options, steps, results };
}

console.log(`[\n${cases.map((scenario) => `  ${JSON.stringify(runScenario(scenario))}`).join(',\n')}\n]`);
