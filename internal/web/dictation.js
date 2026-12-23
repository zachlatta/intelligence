// Dictation (⌘D, Ctrl+D or the mic button) into a textarea: the microphone streams to AssemblyAI's
// streaming speech-to-text with a short-lived token from the server (POST tokenPath), and the words
// come into the box as they are said. With text already in the box they go in at the cursor and
// stay there; in an empty box, stopping sends them (⌘D, Enter or the send button), Edit leaves them
// to change first, and Cancel (Esc) drops them.
//
// dictation({ text, tokenPath, mic, row, label, send, warn }):
//   text      the textarea
//   tokenPath where to POST for a streaming token
//   mic       the button that starts and stops dictation
//   row       the element the dictation bar stands in for while dictating (hidden meanwhile)
//   label()   the send button's name now ("Send", "Start agent")
//   send()    sends what the box holds
//   warn(msg) shows a problem
//   onstart() optional: clears a previous warning when a new dictation session starts
//   onstop(action, willSend) optional: called when the user stops dictation (not programmatic stop)
//   active()  optional: whether keyboard shortcuts should act on this box (e.g. an open dialog)
//   insertOnly optional: always put the words in at the cursor and never send, even into an empty
//             box (a form that saves only on its own button, like a schedule's edit form)
// It answers { stop, destroy }, for a page whose boxes come and go: stop() ends a session that is
// listening and keeps its words in the box, and destroy() also removes the bar and every listener.
//   large     optional: a composer-wide action bar instead of the small row: Cancel (X) on
//             the left, an elapsed mm:ss timer and a microphone level meter in the middle, Edit
//             (pencil) and Send (arrow) on the right. It always offers Edit and Send, even over a
//             draft (the words go in at the cursor; Send sends the whole box). A failure keeps the
//             bar open with Retry and Cancel, and keeps the box as it is.
window.dictation = ({ text, tokenPath, mic, row, label, send = () => {}, warn, active = () => true, onstart = () => {}, onstop = () => {}, insertOnly = false, large = false }) => {
  const bar = document.createElement('div');
  bar.className = large ? 'dictation large' : 'dictation';
  bar.hidden = true;
  const svg = d => '<svg aria-hidden="true" width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round">' + d + '</svg>';
  bar.innerHTML = large
    ? '<button type="button" class="dbtn dcancel" data-act="cancel" aria-label="Cancel dictation" title="Stop and discard (Esc)">' + svg('<path d="M18 6 6 18M6 6l12 12"/>') + '</button>' +
      '<span class="dstatus" role="status"><span class="dtime">00:00</span><span class="dmeter" aria-hidden="true">' + '<i></i>'.repeat(24) + '</span><span class="dtext"></span></span>' +
      '<span class="dactions"><span class="dspin" aria-hidden="true"></span>' +
      '<button type="button" class="dbtn dretry" data-act="retry" hidden title="Try dictating again (Enter)">Retry</button>' +
      '<button type="button" class="dbtn dedit" data-act="edit" aria-label="Edit" title="Stop and keep the words in the box to edit">' + svg('<path d="M12 20h9"/><path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z"/>') + '</button>' +
      '<button type="button" class="dbtn dsend" data-act="send" aria-label="Send" title="Stop and send it all (⌘D or Enter)">' + svg('<path d="M12 19V5M5 12l7-7 7 7"/>') + '</button></span>'
    : '<span class="dstatus"><span class="rec"></span><span class="dtext">Listening…</span></span><span class="dactions">' +
      '<button type="button" class="btn sm" data-act="cancel" title="Stop and discard (Esc)">Cancel</button>' +
      '<button type="button" class="btn sm" data-act="edit" title="Stop and leave the words in the box to edit">Edit</button>' +
      '<button type="button" class="btn sm primary" data-act="send"><span></span><kbd>⌘D</kbd></button></span>';
  row.after(bar);
  const button = act => /** @type {HTMLButtonElement} */ (bar.querySelector('[data-act=' + act + ']'));
  const status = bar.querySelector('.dtext'), editButton = button('edit'), cancelButton = button('cancel');
  const sendButton = button('send'), retryButton = button('retry');
  const clock = bar.querySelector('.dtime'), meterBars = /** @type {HTMLElement[]} */ ([...bar.querySelectorAll('.dmeter i')]);
  // failed: the large bar's session that stopped on an error, kept open for Retry or Cancel
  let failed = null, ticker = 0;
  const setState = (state, msg) => {
    bar.dataset.state = state;
    status.textContent = msg;
    if (!large) return;
    const done = state === 'failed', busy = state === 'finishing';
    retryButton.hidden = !done;
    editButton.hidden = sendButton.hidden = done;
    editButton.disabled = sendButton.disabled = cancelButton.disabled = busy;
  };
  const mmss = ms => { const t = Math.max(0, Math.floor(ms / 1000)); return String(Math.floor(t / 60)).padStart(2, '0') + ':' + String(t % 60).padStart(2, '0'); };
  // tick updates the large bar's timer and level meter (an AnalyserNode on the session's AudioContext)
  function tick(s) {
    clock.textContent = mmss(Date.now() - s.began);
    let level = 0;
    if (s.analyser) {
      const a = s.samples || (s.samples = new Uint8Array(s.analyser.fftSize || 256));
      s.analyser.getByteTimeDomainData(a);
      let sum = 0;
      for (const v of a) sum += ((v - 128) / 128) ** 2;
      level = Math.min(1, Math.sqrt(Math.sqrt(sum / a.length)) * 1.6); // rms, eased so speech fills it
    }
    s.levels = (s.levels || []).concat(level).slice(-meterBars.length);
    const pad = meterBars.length - s.levels.length;
    meterBars.forEach((b, i) => { b.style.transform = 'scaleY(' + Math.max(0.12, i < pad ? 0 : s.levels[i - pad]).toFixed(3) + ')'; });
    bar.style.setProperty('--level', level.toFixed(3));
  }
  const stopTicker = () => { clearInterval(ticker); ticker = 0; };
  const tap = 'class Tap extends AudioWorkletProcessor { process(inputs) { const c = inputs[0] && inputs[0][0];' +
    ' if (c) this.port.postMessage(c.slice(0)); return true; } } registerProcessor("tap", Tap);';
  let session = null;

  const words = s => {
    const parts = [...s.turns.keys()].sort((a, b) => a - b).map(k => s.turns.get(k).trim()).filter(Boolean);
    let out = '';
    for (const p of parts) {
      if (!out) { out = p; continue; }
      // If a turn split mid-sentence, strip the stray trailing period when the next turn continues lowercase.
      if (/[^.]\.$/.test(out) && /^[a-z]/.test(p)) out = out.slice(0, -1);
      out += ' ' + p;
    }
    return out;
  };
  function render(s) {
    const said = words(s);
    const sep = said && s.before && !/\s$/.test(s.before) ? ' ' : '';
    const tail = said && s.after && !/^\s/.test(s.after) ? ' ' : '';
    text.value = s.before + sep + said + tail + s.after;
    const at = (s.before + sep + said).length;
    text.setSelectionRange(at, at);
    text.dispatchEvent(new Event('input'));
  }
  function show(s) {
    const on = !!s;
    bar.hidden = !on; row.hidden = on;
    text.readOnly = on; text.classList.toggle('listening', on);
    if (!on) { stopTicker(); delete bar.dataset.state; return; }
    bar.classList.remove('finishing');
    setState('starting', 'Starting…');
    if (large) {
      editButton.hidden = sendButton.hidden = s.mode === 'append';
      if (s.mode === 'append') { sendButton.hidden = false; sendButton.setAttribute('aria-label', 'Done'); }
      stopTicker();
      s.began = Date.now();
      tick(s);
      ticker = setInterval(() => tick(s), 60);
      return;
    }
    editButton.hidden = s.mode === 'append';
    sendButton.firstChild.textContent = s.mode === 'append' ? 'Done' : label();
    sendButton.title = s.mode === 'append' ? 'Stop dictating (⌘D or Enter)' : 'Stop and send (⌘D or Enter)';
  }
  function release(s) {
    s.stream?.getTracks().forEach(t => t.stop());
    s.ctx?.close().catch(() => {});
    s.stream = s.ctx = s.analyser = null;
  }
  // fail stops a session on an error. The small bar keeps the words to edit (or, before any
  // were heard, puts the box back); the large bar stays open with Retry and Cancel, the box as it is.
  function fail(s, msg, early) {
    if (session !== s) return;
    msg = String(msg || 'it stopped');
    warn('Dictation: ' + msg);
    if (!large) {
      if (!early) return finish(s, 'edit');
      release(s); session = null; text.value = s.original; show(null); text.focus();
      return;
    }
    s.stopping = true;
    s.flush?.();
    release(s);
    try { s.ws?.close(); } catch {}
    session = null;
    failed = s;
    stopTicker();
    if (early) text.value = s.original;
    text.dispatchEvent(new Event('input'));
    bar.classList.remove('finishing');
    text.classList.remove('listening');
    setState('failed', msg.charAt(0).toUpperCase() + msg.slice(1));
  }
  // closeFailed closes the large bar after a failure, keeping the box as it is.
  function closeFailed() {
    failed = null;
    show(null);
    text.dispatchEvent(new Event('input'));
    text.focus();
  }
  function retry() { failed = null; start(); }

  async function start() {
    onstart();
    failed = null;
    const mode = insertOnly || (!large && text.value.trim()) ? 'append' : 'send';
    const s = session = /** @type {any} */ ({ mode, original: text.value, before: text.value.slice(0, text.selectionStart),
      after: text.value.slice(text.selectionEnd), turns: new Map(), queue: [], sent: [], accepted: false, ws: null, stopping: false });
    let closed; s.closed = new Promise(r => closed = r);
    show(s);
    const mintToken = () => fetch(tokenPath, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }).then(async res => {
      if (res.status === 401) { location.href = '/login?next=' + encodeURIComponent(location.pathname); throw new Error('signed out'); }
      if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
      return res.json();
    });
    try {
      const token = mintToken();
      token.catch(() => {});
      if (!navigator.mediaDevices?.getUserMedia) throw new Error('microphone capture is unavailable in this browser or context (HTTPS required)');
      s.stream = await navigator.mediaDevices.getUserMedia({ audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true } });
      if (session !== s) return release(s);
      const AudioCtx = window.AudioContext || window.webkitAudioContext;
      const ctx = s.ctx = new AudioCtx();
      if (ctx.state === 'suspended') await ctx.resume();
      if (!ctx.audioWorklet) throw new Error('this browser does not support AudioWorklet microphone streaming');
      const mod = URL.createObjectURL(new Blob([tap], { type: 'application/javascript' }));
      await ctx.audioWorklet.addModule(mod);
      URL.revokeObjectURL(mod);
      if (session !== s) return release(s);
      // 16-bit PCM in 50ms chunks, queued until the stream opens so nothing said early is lost
      const per = Math.round(ctx.sampleRate / 20);
      let buf = new Int16Array(per), n = 0;
      const push = chunk => {
        if (s.ws?.readyState === WebSocket.OPEN) {
          if (!s.accepted && s.sent.length < 1200) s.sent.push(chunk);
          s.ws.send(chunk);
        } else if (s.queue.length < 1200) {
          s.queue.push(chunk);
        }
      };
      s.flush = () => { if (n) push(buf.slice(0, n).buffer); n = 0; };
      const node = new AudioWorkletNode(ctx, 'tap');
      node.port.onmessage = e => {
        if (!s.stream) return;
        for (const v of e.data) {
          buf[n++] = Math.max(-32768, Math.min(32767, Math.round(v * 32768)));
          if (n === per) { push(buf.buffer); buf = new Int16Array(per); n = 0; }
        }
      };
      const source = ctx.createMediaStreamSource(s.stream);
      source.connect(node);
      node.connect(ctx.destination); // silent; keeps the node pulled
      if (large && ctx.createAnalyser) {
        const analyser = ctx.createAnalyser();
        analyser.fftSize = 256;
        source.connect(analyser);
        s.analyser = analyser;
      }
      setState('connecting', 'Connecting…');
      const { token: t, url, fallbackUrl } = await token;
      if (s.mode === 'cancel') return release(s);
      const connect = (streamURL, tok, canFallback) => {
        const ws = s.ws = new WebSocket(streamURL + '&sample_rate=' + ctx.sampleRate + '&token=' + encodeURIComponent(tok));
        ws.binaryType = 'arraybuffer';
        ws.onopen = () => {
          const pending = s.queue; s.queue = [];
          pending.forEach(c => {
            if (!s.accepted && s.sent.length < 1200) s.sent.push(c);
            ws.send(c);
          });
          if (s.stopping) s.end(); else setState('listening', large ? '' : 'Listening…');
        };
        ws.onmessage = e => {
          const m = JSON.parse(e.data);
          if (m.type === 'Begin') { s.accepted = true; s.sent = []; }
          else if (m.type === 'Turn') { s.accepted = true; s.sent = []; s.turns.set(m.turn_order, m.transcript || ''); if (s.mode !== 'cancel') render(s); }
          else if (m.type === 'Termination') closed();
        };
        ws.onclose = e => {
          if (!s.stopping && !s.accepted && canFallback && fallbackUrl && e.code !== 1000) {
            s.queue = s.sent.concat(s.queue).slice(0, 1200);
            s.sent = [];
            s.ws = null;
            setState('connecting', 'Connecting…');
            mintToken().then(d => {
              if (session !== s || s.mode === 'cancel') return closed();
              connect(d.fallbackUrl || fallbackUrl, d.token, false);
            }).catch(err => {
              if (session === s && !s.stopping) fail(s, err.message);
              closed();
            });
            return;
          }
          if (!s.stopping && e.code !== 1000) fail(s, e.reason || 'the stream closed (' + e.code + ')');
          closed();
        };
        ws.onerror = () => {};
      };
      connect(url, t, !!fallbackUrl);
    } catch (err) {
      closed();
      fail(s, err.name === 'NotAllowedError' ? 'the browser was not allowed to use the microphone' : err.message, true);
    }
  }

  // finish stops the microphone, waits for the last words, then sends, keeps (edit, done) or drops them.
  async function finish(s, action, programmatic = false) {
    if (s.stopping) return;
    s.stopping = true;
    s.flush?.();
    release(s);
    if (action === 'cancel') {
      s.mode = 'cancel';
      s.ws?.close();
    } else {
      bar.classList.add('finishing');
      setState('finishing', 'Finishing…');
      stopTicker();
      s.end = () => { try { s.ws.send(JSON.stringify({ type: 'ForceEndpoint' })); s.ws.send(JSON.stringify({ type: 'Terminate' })); } catch {} };
      if (s.ws?.readyState === WebSocket.OPEN) s.end();
      let timer;
      await Promise.race([s.closed, new Promise(r => timer = setTimeout(r, 8000))]);
      clearTimeout(timer);
      s.ws?.close();
    }
    if (session !== s) return; // failed meanwhile: the failed bar owns the box now
    session = null;
    if (action === 'cancel') text.value = s.original; else render(s);
    text.dispatchEvent(new Event('input'));
    show(null);
    const shouldSend = action === 'send' && Boolean(words(s) || (large && text.value.trim()));
    if (!programmatic) onstop(action, shouldSend);
    if (action === 'cancel' || shouldSend) {
      if (document.activeElement === text) text.blur();
      if (shouldSend) send();
    } else {
      text.focus();
      if (action === 'send') warn('Dictation: heard nothing');
    }
  }

  const toggle = () => session ? finish(session, session.mode === 'append' ? 'done' : 'send') : failed ? retry() : start();
  mic.addEventListener('click', toggle);
  bar.addEventListener('click', e => {
    const a = e.target.closest('[data-act]')?.dataset.act;
    if (!a) return;
    if (failed) { if (a === 'retry') retry(); else if (a === 'cancel') closeFailed(); return; }
    if (session) finish(session, a === 'send' && session.mode === 'append' ? 'done' : a);
  });
  // capture, so these win over the page's own keys while dictating
  const onKey = e => {
    if (!active()) return;
    if ((e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === 'd') {
      e.preventDefault(); e.stopImmediatePropagation(); toggle(); return;
    }
    if ((!session && !failed) || e.isComposing) return;
    if (e.key === 'Escape') { e.preventDefault(); e.stopImmediatePropagation(); if (session) finish(session, 'cancel'); else closeFailed(); }
    else if (e.key === 'Enter') { e.preventDefault(); e.stopImmediatePropagation(); toggle(); }
  };
  document.addEventListener('keydown', onKey, true);
  const stop = () => { if (session) finish(session, 'edit', true); else if (failed) closeFailed(); };
  return {
    stop,
    destroy() {
      stop();
      stopTicker();
      document.removeEventListener('keydown', onKey, true);
      mic.removeEventListener('click', toggle);
      bar.remove();
    },
  };
};
