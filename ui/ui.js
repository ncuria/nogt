// nogt: what every page's script shares. Loaded before each page's own script.
const $ = s => document.querySelector(s);
const el = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text != null) e.textContent = text; return e; };

// api: a JSON request. Logged out (the cookie expired, or the token changed) goes back to the
// login page; any other failure throws with the server's own words, or at least the status.
async function api(path, body) {
  for (let asked = false; ; asked = true) {
    const r = await fetch(path, body ? { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) } : {});
    const j = await r.json().catch(() => ({}));
    if (r.status === 401) { location.reload(); throw new Error('logged out'); }
    // A protected action without a step-up: ask, then send it once more.
    if (r.status === 403 && j.step_up && !asked) {
      if (await stepUp()) continue;
      throw Object.assign(new Error('Not confirmed, so nothing was changed.'), { status: 403 });
    }
    if (!r.ok) throw Object.assign(new Error(j.error || r.statusText || 'HTTP ' + r.status), { status: r.status });
    return j;
  }
}

// stepUp asks for the login token again (see stepup.go), in a proper password form whose
// username names the hub, as the login page's does, so a password manager fills it. True once
// the hub has granted a step-up; false if it was cancelled.
function stepUp() {
  return new Promise(done => {
    const d = el('dialog', 'stepup'), f = el('form');
    f.innerHTML = '<h2>Confirm it’s you</h2><p class="muted">Enter your login token. It’s good for 5 minutes.</p>' +
      '<input type="text" name="username" autocomplete="username" readonly hidden>' +
      '<input type="password" name="password" autocomplete="current-password" aria-label="Login token" required>' +
      '<div class="err" role="alert"></div><div class="row"><button type="button" class="cancel">Cancel</button><button type="submit" class="go">Confirm</button></div>';
    f.username.value = 'nogt @ ' + location.host;
    const finish = ok => { d.close(); d.remove(); done(ok); };
    f.querySelector('.cancel').onclick = () => finish(false);
    d.oncancel = e => { e.preventDefault(); finish(false); };   // Esc
    f.onsubmit = async e => {
      e.preventDefault();
      const go = f.querySelector('.go'); go.disabled = true;
      try {
        const r = await fetch('/api/stepup', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ password: f.password.value }) });
        if (r.ok) return finish(true);
        const j = await r.json().catch(() => ({}));
        f.querySelector('.err').textContent = j.error || 'That didn’t work. Try again.';
        f.password.select();
      } catch (err) { f.querySelector('.err').textContent = 'Couldn’t reach the hub. Try again.'; }
      go.disabled = false;
    };
    d.append(f); document.body.append(d); d.showModal(); f.password.focus();
  });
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
