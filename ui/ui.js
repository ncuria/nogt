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
      if (await stepUp(j.passkeys)) continue;
      throw Object.assign(new Error('Not confirmed, so nothing was changed.'), { status: 403 });
    }
    if (!r.ok) throw Object.assign(new Error(j.error || r.statusText || 'HTTP ' + r.status), { status: r.status });
    return j;
  }
}

// stepUp asks you to confirm it's you (see stepup.go): with a passkey, if the hub has any and
// they work on this page, or the login token, in a proper password form whose username names the
// hub, as the login page's does, so a password manager fills it. True once the hub has granted a
// step-up; false if it was cancelled.
function stepUp(passkeys) {
  return new Promise(done => {
    const d = el('dialog', 'stepup'), f = el('form');
    const withKey = passkeys && passkeysHere();
    f.innerHTML = '<h2>Confirm it’s you</h2>' +
      (withKey ? '<button type="button" class="key">Use a passkey</button><p class="muted">Or enter your login token. Either is good for 5 minutes.</p>'
               : '<p class="muted">Enter your login token. It’s good for 5 minutes.</p>') +
      '<input type="text" name="username" autocomplete="username" readonly hidden>' +
      '<input type="password" name="password" autocomplete="current-password" aria-label="Login token" required>' +
      '<div class="err" role="alert"></div><div class="row"><button type="button" class="cancel">Cancel</button><button type="submit" class="go">Confirm</button></div>';
    f.username.value = 'nogt @ ' + location.host;
    const finish = ok => { d.close(); d.remove(); done(ok); };
    f.querySelector('.cancel').onclick = () => finish(false);
    if (withKey) f.querySelector('.key').onclick = async () => {
      try { await usePasskey('/api/stepup/passkey/begin', '/api/stepup/passkey'); finish(true); }
      catch (e) { f.querySelector('.err').textContent = passkeyError(e); }
    };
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
    d.append(f); document.body.append(d); d.showModal(); if (!withKey) f.password.focus();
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

// ---- passkeys (passkeys.go) ----

// The browser's passkey data is binary; the hub's JSON carries it as base64url.
const b64u = {
  enc: buf => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, ''),
  dec: s => Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - s.length % 4) % 4)), c => c.charCodeAt(0)),
};

// passkeysHere: passkeys can work on this page: browsers allow them only on a secure page reached
// by a name, not by an IP address.
function passkeysHere() {
  return !!window.PublicKeyCredential && isSecureContext && !/^[\d.]+$|:/.test(location.hostname);
}

async function postJSON(path, body) {
  const r = await fetch(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw Object.assign(new Error(j.error || r.statusText || 'HTTP ' + r.status), { status: r.status });
  return j;
}

// usePasskey: a passkey's answer to a challenge from begin (to log in, or to step up), sent to finish.
async function usePasskey(begin, finish) {
  const o = await postJSON(begin, {});
  const cred = await navigator.credentials.get({ publicKey: { challenge: b64u.dec(o.challenge), rpId: o.rpId, timeout: o.timeout,
    userVerification: o.userVerification, allowCredentials: o.allowCredentials.map(c => ({ type: c.type, id: b64u.dec(c.id) })) } });
  const r = cred.response;
  return postJSON(finish, { challenge: o.challenge, id: cred.id, clientDataJSON: b64u.enc(r.clientDataJSON),
    authenticatorData: b64u.enc(r.authenticatorData), signature: b64u.enc(r.signature) });
}

// addPasskey makes a passkey for this hub and registers it (asking for a step-up first if needed).
async function addPasskey(name) {
  const o = await api('/api/passkeys/begin', {});
  const cred = await navigator.credentials.create({ publicKey: { ...o, challenge: b64u.dec(o.challenge),
    user: { ...o.user, id: b64u.dec(o.user.id) }, excludeCredentials: o.excludeCredentials.map(c => ({ type: c.type, id: b64u.dec(c.id) })) } });
  return api('/api/passkeys/add', { challenge: o.challenge, name,
    clientDataJSON: b64u.enc(cred.response.clientDataJSON), attestationObject: b64u.enc(cred.response.attestationObject) });
}

// passkeyError: what to say when a passkey wasn't used.
function passkeyError(e) {
  if (e && e.name === 'NotAllowedError') return 'The passkey wasn’t used (cancelled, or it timed out).';
  if (e && e.name === 'InvalidStateError') return 'That passkey is already registered here.';
  return (e && e.message) || 'That didn’t work.';
}
