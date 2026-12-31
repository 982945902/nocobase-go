const seedStaff = [
  { name: 'Amara Chen', role: 'Product Designer', department: 'Design', email: 'amara.chen@example.com' },
  { name: 'Daniel Brooks', role: 'Engineering Manager', department: 'Engineering', email: 'daniel.brooks@example.com' },
  { name: 'Fatima Hassan', role: 'People Partner', department: 'People', email: 'fatima.hassan@example.com' },
  { name: 'Jules Rivera', role: 'Support Lead', department: 'Customer Success', email: 'jules.rivera@example.com' },
  { name: 'Marcus Okafor', role: 'Software Engineer', department: 'Engineering', email: 'marcus.okafor@example.com' },
  { name: 'Priya Patel', role: 'Product Manager', department: 'Product', email: 'priya.patel@example.com' },
];

const staffFields = ['name', 'role', 'department', 'email'];
const storageKey = 'feedback-loop.personnel.staff';

export function filterStaff(staff, { query = '' } = {}) {
  const terms = query.trim().toLowerCase().split(/\s+/).filter(Boolean);
  if (terms.length === 0) return staff;

  return staff.filter((member) => {
    const searchable = staffFields.map((field) => member[field].toLowerCase());
    return terms.every((term) => searchable.some((value) => value.includes(term)));
  });
}

export function readStaffEntry(fields) {
  const entry = {};
  for (const field of staffFields) {
    const value = fields.get(field)?.trim();
    if (!value) return { missingField: field };
    entry[field] = value;
  }
  return { entry };
}

function loadEntries() {
  try {
    const entries = JSON.parse(localStorage.getItem(storageKey));
    return Array.isArray(entries) ? entries : [];
  } catch {
    return [];
  }
}

function mountDirectory() {
  let entries = loadEntries();
  const filters = { query: '' };
  const searchInput = document.querySelector('#staff-search');
  const list = document.querySelector('#staff-list');
  const resultsStatus = document.querySelector('#results-status');
  const form = document.querySelector('#staff-form');
  const formStatus = document.querySelector('#form-status');
  const card = document.querySelector('#staff-card');

  function renderDirectory() {
    const visible = filterStaff([...seedStaff, ...entries], filters);
    const rows = document.createDocumentFragment();
    for (const member of visible) {
      const row = card.content.cloneNode(true);
      row.querySelector('.avatar').textContent = member.name.split(/\s+/).slice(0, 2).map((word) => Array.from(word)[0]).join('').toUpperCase();
      row.querySelector('h3').textContent = member.name;
      row.querySelector('.staff-role').textContent = member.role;
      row.querySelector('.department').textContent = member.department;
      const email = row.querySelector('.staff-email');
      email.textContent = member.email;
      email.href = `mailto:${encodeURIComponent(member.email).replace('%40', '@')}`;
      rows.append(row);
    }
    list.replaceChildren(rows);
    resultsStatus.textContent = visible.length
      ? `${visible.length} staff ${visible.length === 1 ? 'member' : 'members'}`
      : 'No staff match your search.';
  }

  searchInput.addEventListener('input', () => {
    filters.query = searchInput.value;
    renderDirectory();
  });

  form.addEventListener('input', (event) => {
    event.target.setCustomValidity('');
    formStatus.textContent = '';
  });

  form.addEventListener('submit', (event) => {
    event.preventDefault();
    const { entry, missingField } = readStaffEntry(new FormData(form));
    if (missingField) {
      const input = form.elements.namedItem(missingField);
      input.setCustomValidity('Enter a value with at least one non-space character.');
      input.reportValidity();
      return;
    }

    const updatedEntries = [entry, ...entries];
    try {
      localStorage.setItem(storageKey, JSON.stringify(updatedEntries));
    } catch {
      formStatus.textContent = 'Staff could not be saved in this browser.';
      return;
    }
    entries = updatedEntries;
    form.reset();
    filters.query = '';
    searchInput.value = '';
    renderDirectory();
    formStatus.textContent = `Added ${entry.name} to the directory.`;
  });

  renderDirectory();
}

if (typeof document !== 'undefined') mountDirectory();
