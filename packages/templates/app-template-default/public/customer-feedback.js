(() => {
  'use strict';

  const endpoint = 'http://127.0.0.1:43128/tickets';
  const statuses = {
    queued: 'Queued',
    developing: 'Developing',
    testing: 'Testing',
    deployed: 'Deployed',
    failed: 'Failed',
  };

  function mount() {
    if (document.querySelector('[data-customer-feedback-widget]')) return;

    const host = document.createElement('div');
    host.dataset.customerFeedbackWidget = '';
    const shadow = host.attachShadow({ mode: 'open' });
    shadow.innerHTML = `
      <style>
        :host {
          position: fixed;
          inset-inline-end: max(1rem, env(safe-area-inset-right));
          inset-block-end: max(1rem, env(safe-area-inset-bottom));
          z-index: 1000;
          color-scheme: light dark;
          color: CanvasText;
          font: 1rem/1.5 system-ui, sans-serif;
        }
        details {
          inline-size: max-content;
          max-inline-size: calc(100vw - 2rem);
          background: Canvas;
          border: 1px solid GrayText;
          border-radius: 0.75rem;
          box-shadow: 0 0.5rem 2rem #0003;
        }
        summary {
          padding: 0.75rem 1rem;
          cursor: pointer;
          font-weight: 600;
        }
        .panel {
          box-sizing: border-box;
          inline-size: min(23rem, calc(100vw - 2rem));
          max-block-size: min(34rem, calc(100dvh - 6rem));
          padding: 0 1rem 1rem;
          overflow: auto;
          overscroll-behavior: contain;
        }
        label { display: block; margin-block-end: 0.25rem; }
        input, button {
          box-sizing: border-box;
          font: inherit;
          font-size: max(1rem, 1em);
          min-block-size: 3rem;
          padding: 0.5rem 0.75rem;
          border: 1px solid GrayText;
          border-radius: 0.375rem;
        }
        input { inline-size: 100%; }
        input[aria-invalid='true'] { border-style: dashed; }
        button { cursor: pointer; }
        button:disabled { cursor: default; }
        button[type='submit'] { margin-block-start: 0.5rem; }
        :focus-visible { outline: 2px solid Highlight; outline-offset: 2px; }
        header { display: flex; align-items: center; justify-content: space-between; gap: 0.5rem; }
        h2 { font-size: 1rem; margin: 0; }
        p { margin: 0.5rem 0; overflow-wrap: anywhere; }
        p:empty { margin: 0; }
        ul { list-style: none; padding: 0; margin: 0; }
        li { border-block-start: 1px solid GrayText; padding-block: 0.625rem; overflow-wrap: anywhere; }
        li p { white-space: pre-wrap; }
      </style>
      <details>
        <summary>Customer feedback</summary>
        <div class="panel">
          <form method="post" aria-label="Send feedback">
            <label for="feedback-title">What should we improve? (required)</label>
            <input id="feedback-title" name="title" type="text" required aria-invalid="false">
            <p id="feedback-title-error" hidden>Enter a feedback title.</p>
            <button type="submit">Send feedback</button>
            <p class="submission-status" role="status"></p>
          </form>
          <section aria-labelledby="feedback-tickets-heading">
            <header>
              <h2 id="feedback-tickets-heading">Feedback tickets</h2>
              <button type="button">Refresh</button>
            </header>
            <p class="list-status" role="status"></p>
            <ul></ul>
          </section>
        </div>
      </details>`;

    const panel = shadow.querySelector('details');
    const form = shadow.querySelector('form');
    const titleInput = shadow.querySelector('input');
    const titleError = shadow.querySelector('#feedback-title-error');
    const submit = shadow.querySelector('button[type="submit"]');
    const refresh = shadow.querySelector('button[type="button"]');
    const submissionStatus = shadow.querySelector('.submission-status');
    const listStatus = shadow.querySelector('.list-status');
    const list = shadow.querySelector('ul');
    let tickets = [];
    let activeRead;
    let poll;
    form.action = endpoint;

    function setTitleInvalid(invalid) {
      titleInput.setAttribute('aria-invalid', String(invalid));
      titleError.hidden = !invalid;
      if (invalid) titleInput.setAttribute('aria-describedby', titleError.id);
      else titleInput.removeAttribute('aria-describedby');
    }

    function renderTickets() {
      const rows = document.createDocumentFragment();
      for (const ticket of tickets) {
        const row = document.createElement('li');
        const title = document.createElement('strong');
        title.textContent = `#${ticket.id} ${ticket.title}`;
        const status = Object.hasOwn(statuses, ticket.status) ? statuses[ticket.status] : ticket.status;
        row.append(title, document.createElement('br'), status);
        if (ticket.detail) {
          const detail = document.createElement('p');
          detail.textContent = ticket.detail;
          row.append(detail);
        }
        rows.append(row);
      }
      list.replaceChildren(rows);
      listStatus.textContent = tickets.length ? '' : 'No feedback tickets yet.';
    }

    async function loadTickets(showLoading = false) {
      activeRead?.abort();
      const request = new AbortController();
      activeRead = request;
      refresh.disabled = true;
      if (showLoading) listStatus.textContent = 'Loading feedback tickets…';
      try {
        const response = await fetch(endpoint, {
          cache: 'no-store',
          signal: AbortSignal.any([request.signal, AbortSignal.timeout(10_000)]),
        });
        if (!response.ok) throw new Error(`HTTP ${response.status}`);
        const result = await response.json();
        if (request.signal.aborted) return;
        tickets = result;
        renderTickets();
      } catch {
        if (!request.signal.aborted) listStatus.textContent = 'Could not load feedback tickets. Select Refresh to retry.';
      } finally {
        if (activeRead === request) {
          activeRead = undefined;
          refresh.disabled = false;
        }
      }
    }

    titleInput.addEventListener('invalid', () => setTitleInvalid(true));
    titleInput.addEventListener('input', () => {
      titleInput.setCustomValidity('');
      if (titleInput.value.trim()) setTitleInvalid(false);
    });

    form.addEventListener('submit', async (event) => {
      event.preventDefault();
      if (submit.disabled) return;
      const title = titleInput.value.trim();
      if (!title) {
        titleInput.setCustomValidity(titleError.textContent);
        titleInput.reportValidity();
        return;
      }

      submit.disabled = true;
      submissionStatus.textContent = 'Sending feedback…';
      try {
        const response = await fetch(endpoint, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ title }),
          signal: AbortSignal.timeout(10_000),
        });
        if (!response.ok) throw new Error(`HTTP ${response.status}`);
        const ticket = await response.json();
        if (titleInput.value.trim() === title) titleInput.value = '';
        setTitleInvalid(false);
        tickets = [ticket, ...tickets.filter(({ id }) => id !== ticket.id)];
        renderTickets();
        submissionStatus.textContent = `Feedback sent as ticket #${ticket.id}.`;
        if (panel.open) void loadTickets();
      } catch {
        submissionStatus.textContent = 'Could not confirm submission. Check the ticket list before trying again.';
      } finally {
        submit.disabled = false;
      }
    });

    refresh.addEventListener('click', () => void loadTickets(true));
    panel.addEventListener('toggle', () => {
      clearInterval(poll);
      if (panel.open) {
        void loadTickets(tickets.length === 0);
        poll = setInterval(() => {
          if (!document.hidden && !activeRead && !submit.disabled) void loadTickets();
        }, 5_000);
      } else {
        activeRead?.abort();
      }
    });

    document.body.append(host);
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', mount, { once: true });
  } else {
    mount();
  }
})();
