import assert from 'node:assert/strict';
import test from 'node:test';
import { filterStaff, readStaffEntry } from '../app.js';

const staff = [
  { name: 'Ada Reyes', role: 'Software Engineer', department: 'Engineering', email: 'ada@example.com' },
  { name: 'Mina Tan', role: 'Engineering Recruiter', department: 'People', email: 'mina@example.com' },
];

test('search is case-insensitive and matches every term across staff fields', () => {
  assert.deepEqual(filterStaff(staff, { query: '  REYES   software ' }), [staff[0]]);
  assert.deepEqual(filterStaff(staff, { query: 'people' }), [staff[1]]);
  assert.deepEqual(filterStaff(staff, { query: 'mina@' }), [staff[1]]);
  assert.deepEqual(filterStaff(staff, { query: 'Ada People' }), []);
});

test('clearing search restores every staff member in directory order', () => {
  assert.deepEqual(filterStaff(staff, { query: '   ' }), staff);
  assert.deepEqual(filterStaff(staff), staff);
});

test('a submitted staff entry is trimmed and searchable by its department', () => {
  const fields = new FormData();
  const member = { name: 'Alex Lee', role: 'Editor', department: 'Communications', email: 'alex@example.com' };
  for (const [key, value] of Object.entries(member)) fields.set(key, ` ${value} `);

  const { entry } = readStaffEntry(fields);
  assert.deepEqual(entry, member);
  assert.deepEqual(filterStaff([...staff, entry], { query: 'communications' }), [member]);
});

test('staff submissions identify whitespace-only and missing required fields', () => {
  const fields = new FormData();
  fields.set('name', 'Alex Lee');
  fields.set('role', '  ');
  assert.deepEqual(readStaffEntry(fields), { missingField: 'role' });
  fields.set('role', 'Editor');
  assert.deepEqual(readStaffEntry(fields), { missingField: 'department' });
});
