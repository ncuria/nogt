// nogt: what every page's script shares. Loaded before each page's own script.
const $ = s => document.querySelector(s);
const el = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text != null) e.textContent = text; return e; };

// api: a JSON request. Logged out (the cookie expired, or the token changed) goes back to the
// login page; any other failure throws with the server's own words, or at least the status.
async function api(path, body) {
  const r = await fetch(path, body ? { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) } : {});
  const j = await r.json().catch(() => ({}));
  if (r.status === 401) { location.reload(); throw new Error('logged out'); }
  if (!r.ok) throw Object.assign(new Error(j.error || r.statusText || 'HTTP ' + r.status), { status: r.status });
  return j;
}

// A command with a Copy button.
function commandRow(text) {
  const row = el('div', 'cmd'), b = el('button', null, 'Copy');
  b.type = 'button';
  b.setAttribute('aria-label', 'Copy: ' + text);
  b.onclick = async () => {
    try { await navigator.clipboard.writeText(text); b.textContent = 'Copied'; } catch (e) { b.textContent = 'Select and copy'; }
    setTimeout(() => b.textContent = 'Copy', 1500);
  };
  row.append(el('pre', null, text), b);
  return row;
}

// Steps from the hub: a paragraph each, then its commands.
function renderSteps(steps) {
  const ol = el('ol', 'steps');
  for (const st of steps) {
    const li = el('li'); li.append(el('p', null, st.text));
    for (const c of st.commands) li.append(commandRow(c));
    ol.append(li);
  }
  return ol;
}
