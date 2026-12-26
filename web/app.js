'use strict';

const $ = (selector, root = document) => root.querySelector(selector);
const $$ = (selector, root = document) => [...root.querySelectorAll(selector)];
const escapeHtml = value => String(value ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
let adminKey = sessionStorage.getItem('hearth-admin-key') || '';
let config = null;
let socket = null, audioContext = null, micStream = null, processor = null, micSource = null;
let playbackAt = 0, playingSources = new Set(), connecting = false, conversationId = 0;
let lastTranscriptRole = null, lastTranscriptContent = null;
let voiceReady = false;

function showPage(page) {
  $$('.page').forEach(el => el.classList.toggle('active', el.id === `${page}-page`));
  $$('[data-page]').forEach(el => el.classList.toggle('active', el.dataset.page === page));
  $('#breadcrumb').textContent = page.toUpperCase();
  window.location.hash = page;
}
$$('[data-page]').forEach(el => el.addEventListener('click', () => showPage(el.dataset.page)));
$$('[data-go]').forEach(el => el.addEventListener('click', () => showPage(el.dataset.go)));
window.addEventListener('hashchange', () => showPage(location.hash === '#settings' ? 'settings' : 'home'));
showPage(location.hash === '#settings' ? 'settings' : 'home');
$('#today').textContent = new Intl.DateTimeFormat(undefined, {weekday:'long', month:'long', day:'numeric'}).format(new Date()).toUpperCase();
$('#admin-key').value = adminKey;

async function api(path, options = {}) {
  const response = await fetch(path, {...options, headers: {'Authorization': `Bearer ${adminKey}`, ...(options.body ? {'Content-Type':'application/json'} : {}), ...(options.headers || {})}});
  const data = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(data.error || `Request failed (${response.status})`);
  return data;
}
function setAuthMessage(message, kind = '') {
  const el = $('#auth-message'); el.textContent = message; el.className = `field-help ${kind}`;
}
$('#sign-out').addEventListener('click', () => {
  sessionStorage.removeItem('hearth-admin-key');
  sessionStorage.removeItem('hearth-voice-client');
  stopConversation();
  location.reload();
});
$('#clear-transcript').addEventListener('click', () => {
  $('#transcript').replaceChildren();
  $('#transcript-empty').classList.remove('hidden');
  lastTranscriptContent = lastTranscriptRole = null;
});
function showSetup() {
  $('#sign-out').classList.toggle('hidden', !config);
  const ready = Boolean(config?.openai_key);
  $('.welcome-card h3').textContent = ready ? config.voice + ' · ' + config.model : 'Connect your assistant.';
  $('.welcome-card p').textContent = ready
    ? `MCP servers enabled · ${config.mcp.filter(s => s.enabled).length} · Hermes ${config.hermes.enabled ? 'on' : 'off'} · ${config.idle_seconds}s idle timeout`
    : config ? 'Add an OpenAI key in Settings to enable voice and Assist.' : 'Open Settings and enter the admin key from your .env file to get started.';
  if (!socket && !connecting) {
    $('#voice-status').textContent = ready ? 'Ready when you are' : 'Setup needed';
    $('#voice-button span:nth-child(2)').textContent = ready ? 'Start a conversation' : 'Set up voice';
  }
}
showSetup();
async function loadConfig() {
  try {
    config = await api('/api/config');
    sessionStorage.setItem('hearth-admin-key', adminKey);
    setAuthMessage('Connected. Your key is saved for this browser session.', 'success');
    renderSettings();
  } catch (error) {
    config = null;
    showSetup();
    sessionStorage.removeItem('hearth-admin-key');
    setAuthMessage(error.message, 'error');
    $('#settings-dynamic').innerHTML = '<section class="settings-card locked-card"><span class="lock-symbol">✳</span><h3>Let’s get you connected.</h3><p>Enter your admin key above to see your settings.</p></section>';
  }
}
$('#auth-form').addEventListener('submit', event => { event.preventDefault(); adminKey = $('#admin-key').value.trim(); if (!adminKey) { setAuthMessage('Enter your admin key to continue.', 'error'); return; } loadConfig(); });
if (adminKey) loadConfig();

function field(label, name, value, options = {}) {
  const type = options.type || 'text';
  const attrs = options.min === undefined ? '' : ` required min="${options.min}" max="${options.max}"`;
  return `<div><label for="${name}">${label}</label><input id="${name}" name="${name}" type="${type}" value="${escapeHtml(value)}"${attrs}>${options.help ? `<p class="field-help">${options.help}</p>` : ''}</div>`;
}
function renderSettings() {
  showSetup();
  const h = config.hermes || {};
  $('#settings-dynamic').innerHTML = `<form id="config-form">
    <section class="settings-card"><div class="settings-card-head"><div><div class="card-kicker">02 / THE ASSISTANT</div><h2>Model and voice</h2><p>Choose the models, voice, and personality behind Hearth.</p></div><span class="settings-symbol">✳</span></div><div class="settings-fields">
      ${field('OpenAI API key','openai_key',config.openai_key,{type:'password',help:'Keep the masked value to retain your key. Clear it to remove the key.'})}
      <div class="field-grid">${field('Realtime model','model',config.model)}${field('Voice','voice',config.voice)}</div>
      ${field('Text model','text_model',config.text_model)}
      <div class="field-grid">
        ${field('Idle timeout (seconds)','idle_seconds',config.idle_seconds,{type:'number',min:10,max:300,help:'10–300 seconds. Hearth can finish sooner after a simple command or when you say you’re done.'})}
        ${field('Continuation window (seconds)','continuation_seconds',config.continuation_seconds,{type:'number',min:0,max:300,help:'Restart voice on the same Voice PE or browser tab within this time to resume the conversation. Set 0 to always start fresh. Maximum 300 seconds.'})}
      </div>
      <div><label for="instructions">Assistant instructions</label><textarea id="instructions" name="instructions">${escapeHtml(config.instructions)}</textarea><p class="field-help">Tell Hearth how you’d like it to help.</p></div>
    </div></section>
    <section class="settings-card">
      <div class="settings-card-head"><div><div class="card-kicker">03 / VOICE PE</div><h2>Wake phrases</h2>
        <p>Say “Hey Jarvis, turn on the lights” in one breath. Hearth checks the phrase locally before starting a live conversation.</p></div></div>
      <div class="settings-fields">
        <div><label for="wake-phrases">English phrases, one per line</label>
          <textarea id="wake-phrases" aria-describedby="wake-help" placeholder="Hey Jarvis&#10;Okay computer">${escapeHtml((config.wake_phrases || []).join('\n'))}</textarea>
          <p class="field-help" id="wake-help">Choose up to 10 short phrases of 1–5 words each. Use letters, digits, apostrophes or hyphens. Choose a distinctive two-word phrase. For unusual names, add an alternate spelling on a separate line. Leave blank to reject all server-checked wakes.</p>
        </div>
        <p class="field-help">Requires the <strong>wake</strong> Compose profile and updated firmware. The default <strong>speech</strong> mode checks ordinary room speech on your Hearth server. Each candidate sends up to 2.4 seconds, or 4 seconds for longer phrases. The <strong>verified</strong> mode only sends clips after a matching device model fires. Local-only firmware and button starts ignore this list.</p>
      </div>
    </section>
    <section class="settings-card"><div class="settings-card-head"><div><div class="card-kicker">04 / PROVIDERS</div><h2>Hermes and MCP</h2><p>Anyone who can speak to the device can use the tools you enable. Limit access in Hermes and Home Assistant.</p></div><span class="settings-symbol">⌘</span></div><div class="settings-fields"><div class="check-row"><input type="checkbox" id="hermes-enabled" ${h.enabled ? 'checked' : ''}><label for="hermes-enabled">Enable Hermes</label></div>
      <div class="field-grid">${field('Hermes URL','hermes-url',h.url)}${field('Hermes model','hermes-model',h.model)}</div>${field('Hermes API key','hermes-key',h.key,{type:'password',help:'Keep the masked value to retain your saved key.'})}</div>
      <div id="mcp-list"></div><div class="settings-actions"><button type="button" class="outline-button" id="add-mcp">+ Add MCP server</button></div>
    </section>
    <div class="settings-actions"><button class="secondary-button" type="submit">Save settings <span>↗</span></button><span id="save-message" class="field-help" aria-live="polite"></span></div>
  </form>
  <section class="settings-card"><div class="settings-card-head"><div><div class="card-kicker">05 / CONNECTIONS</div><h2>Connection checks and keys</h2><p>Check your saved connections and view keys for your devices.</p></div><span class="settings-symbol">⌁</span></div><div class="settings-actions"><button type="button" class="outline-button" id="check-button">Check connections</button><button type="button" class="outline-button" id="keys-button">Show device keys</button></div><div id="check-results" aria-live="polite"></div><div id="key-results" aria-live="polite"></div></section>`;
  (config.mcp || []).forEach(addMcp);
  $('#add-mcp').addEventListener('click', () => addMcp({name:'',url:'',token:'',enabled:true,allow:[]}));
  $('#config-form').addEventListener('submit', saveConfig);
  $('#check-button').addEventListener('click', checkConnections);
  $('#keys-button').addEventListener('click', showKeys);
}
let mcpIndex = 0;
function addMcp(server) {
  const i = mcpIndex++;
  const entry = document.createElement('div'); entry.className = 'tool-entry';
  entry.innerHTML = `<div class="tool-header"><h3>MCP server</h3><button type="button" class="text-button remove-mcp">Remove</button></div><div class="settings-fields"><div class="check-row"><input type="checkbox" id="mcp-enabled-${i}" class="mcp-enabled" ${server.enabled ? 'checked' : ''}><label for="mcp-enabled-${i}">Enable this server</label></div><div class="field-grid">${field('Name',`mcp-name-${i}`,server.name)}${field('URL',`mcp-url-${i}`,server.url)}</div>${field('Bearer token',`mcp-token-${i}`,server.token,{type:'password',help:'Re-enter your token if the server name or URL changes.'})}${field('Allowed tools',`mcp-allow-${i}`,(server.allow || []).join(', '),{help:'Comma-separated original tool names. Leave blank to allow all tools.'})}</div>`;
  entry.querySelector('.remove-mcp').addEventListener('click', () => entry.remove());
  $('#mcp-list').append(entry);
}
function readMcpServer(entry) {
  const value = name => $(`[id^="mcp-${name}-"]`, entry).value;
  return {
    name: value('name').trim(),
    url: value('url').trim(),
    token: value('token'),
    enabled: $('.mcp-enabled', entry).checked,
    allow: value('allow').split(',').map(s => s.trim()).filter(Boolean),
  };
}

function readSettings() {
  return {
    model: $('#model').value.trim(),
    voice: $('#voice').value.trim(),
    text_model: $('#text_model').value.trim(),
    instructions: $('#instructions').value,
    idle_seconds: Number($('#idle_seconds').value),
    continuation_seconds: Number($('#continuation_seconds').value),
    openai_key: $('#openai_key').value,
    wake_phrases: $('#wake-phrases').value.split('\n').map(s => s.trim()).filter(Boolean),
    hermes: {
      enabled: $('#hermes-enabled').checked,
      url: $('#hermes-url').value.trim(),
      key: $('#hermes-key').value,
      model: $('#hermes-model').value.trim(),
    },
    mcp: $$('.tool-entry', $('#mcp-list')).map(readMcpServer),
  };
}

async function saveConfig(event) {
  event.preventDefault();
  const message = $('#save-message');
  message.textContent = 'Saving…';
  message.className = 'field-help';
  try {
    config = await api('/api/config', {method: 'PUT', body: JSON.stringify(readSettings())});
    renderSettings();
    $('#save-message').textContent = 'Settings saved.';
    $('#save-message').classList.add('success');
  } catch (error) {
    message.textContent = error.message;
    message.classList.add('error');
  }
}
async function checkConnections() {
  const result = $('#check-results'); result.textContent = 'Checking saved connections…';
  try { const data = await api('/api/check',{method:'POST'}); result.innerHTML = (data.checks || []).map(c => `<div class="check-result ${c.ok ? '' : 'bad'}"><strong>${c.ok ? '✓' : '✕'} ${escapeHtml(c.name)}</strong><p>${escapeHtml(c.message)}</p>${c.tools?.length ? `<p>Tools: ${escapeHtml(c.tools.join(', '))}</p>` : ''}</div>`).join('') || '<p>No connections to check.</p>'; }
  catch(error) { result.textContent = error.message; }
}
async function showKeys() {
  const result = $('#key-results');
  if (result.dataset.shown === 'true') { result.textContent = ''; result.dataset.shown = 'false'; $('#keys-button').textContent = 'Show device keys'; return; }
  try {
    const data = await api('/api/keys');
    result.innerHTML = `<div class="tool-entry"><label>Device key</label><p class="key-display">${escapeHtml(data.device_key)}</p><button type="button" class="outline-button copy-device">Copy device key</button><label>Assist key</label><p class="key-display">${escapeHtml(data.assist_key)}</p><button type="button" class="outline-button copy-assist">Copy assist key</button><p class="field-help copy-message" aria-live="polite"></p></div>`;
    for (const [selector, key] of [['.copy-device', data.device_key], ['.copy-assist', data.assist_key]]) $(selector, result).addEventListener('click', async () => { try { await navigator.clipboard.writeText(key); $('.copy-message', result).textContent = 'Copied to clipboard.'; } catch { $('.copy-message', result).textContent = 'Copy unavailable; select the key above to copy it.'; } });
    result.dataset.shown = 'true'; $('#keys-button').textContent = 'Hide device keys';
  }
  catch(error) { result.textContent = error.message; }
}

function setVoiceStatus(status, hint) { $('#voice-status').textContent = status; if (hint !== undefined) $('#voice-hint').textContent = hint; }
function addMessage(role, text) {
  if (!text) return;
  $('#transcript-empty').classList.add('hidden');
  const el = document.createElement('div'); el.className = 'message';
  const label = document.createElement('strong'); label.textContent = role || 'Hearth';
  const content = document.createElement('div'); content.textContent = text;
  el.append(label, content); $('#transcript').append(el);
}
function appendTranscript(role, text) {
  if (!text) return;
  if (lastTranscriptRole !== role || !lastTranscriptContent) {
    addMessage(role === 'user' ? 'You' : 'Hearth', text);
    lastTranscriptContent = $('#transcript').lastElementChild.lastElementChild;
    lastTranscriptRole = role;
  } else lastTranscriptContent.textContent += text;
}
function clearPlayback() {
  for (const source of playingSources) { try { source.stop(); } catch {} }
  playingSources.clear();
  // The next frame must use its own AudioContext's clock, even after a restart.
  playbackAt = 0;
}
function playAudio(bytes) {
  if (!audioContext || bytes.byteLength < 2) return;
  const view = new DataView(bytes); const length = Math.floor(bytes.byteLength / 2);
  const buffer = audioContext.createBuffer(1, length, 16000); const channel = buffer.getChannelData(0);
  for (let i = 0; i < length; i++) channel[i] = view.getInt16(i * 2, true) / 32768;
  const source = audioContext.createBufferSource(); source.buffer = buffer; source.connect(audioContext.destination);
  playbackAt = Math.max(playbackAt, audioContext.currentTime + 0.02); source.start(playbackAt); playbackAt += buffer.duration;
  playingSources.add(source); source.onended = () => playingSources.delete(source);
}
function stopConversation(message = 'Ready when you are', drain = false) {
  conversationId++; connecting = false; voiceReady = false;
  const oldSocket = socket; socket = null; if (oldSocket && oldSocket.readyState < 2) oldSocket.close();
  if (processor) { processor.disconnect(); processor.onaudioprocess = null; processor = null; }
  if (micSource) { micSource.disconnect(); micSource = null; }
  if (micStream) { micStream.getTracks().forEach(track => track.stop()); micStream = null; }
  // A normal server end can arrive before the last scheduled frame plays.
  // Manual stop, disconnect and page exit still silence the speaker immediately.
  if (drain && playingSources.size && playbackAt > audioContext.currentTime) {
    const id = conversationId;
    const last = [...playingSources].at(-1);
    last.onended = () => { if (id === conversationId) stopConversation(message); };
    setVoiceStatus('Speaking', 'Your microphone is off.');
    return;
  }
  clearPlayback(); if (audioContext) { audioContext.close().catch(() => {}); audioContext = null; }
  $('#voice-orb').classList.remove('active'); $('#voice-button').innerHTML = '<span class="button-mic">◉</span><span>Start a conversation</span><span class="button-arrow">↗</span>';
  setVoiceStatus(message, 'Your microphone is only on during a conversation.');
}
function handleEvent(event) {
  switch (event.type) {
    case 'ready': voiceReady = true; setVoiceStatus('Connected', 'Your microphone is on.'); break;
    case 'listening': setVoiceStatus('Listening', 'Go ahead, I’m here.'); break;
    case 'thinking': setVoiceStatus('Thinking', 'One moment.'); break;
    case 'speaking': setVoiceStatus('Speaking', 'You can speak to interrupt.'); break;
    case 'clear': clearPlayback(); break;
    case 'transcript': appendTranscript(event.role || 'assistant', event.message); break;
    case 'tool': lastTranscriptRole = null; addMessage('Tool', event.message); break;
    case 'error': addMessage('Notice', event.message || 'Something went wrong.'); setVoiceStatus('Something went wrong', event.message || 'Please try again.'); break;
    case 'end': stopConversation(event.message || 'Conversation ended', true); break;
  }
}
async function startConversation() {
  if (!config?.openai_key) {
    showPage('settings');
    if (!config) $('#admin-key').focus();
    else $('#openai_key').focus();
    return;
  }
  if (!window.isSecureContext || !navigator.mediaDevices?.getUserMedia) { setVoiceStatus('Microphone unavailable', 'Use HTTPS or localhost to enable microphone access.'); return; }
  const id = ++conversationId; lastTranscriptRole = null; lastTranscriptContent = null; connecting = true; setVoiceStatus('Connecting', 'Getting your microphone ready…');
  $('#voice-button').innerHTML = '<span class="button-mic">■</span><span>End conversation</span><span class="button-arrow">×</span>';
  try {
    const stream = await navigator.mediaDevices.getUserMedia({audio:{channelCount:1,echoCancellation:true,noiseSuppression:true}});
    if (id !== conversationId) { stream.getTracks().forEach(track => track.stop()); return; }
    micStream = stream; audioContext = new (window.AudioContext || window.webkitAudioContext)(); await audioContext.resume();
    if (id !== conversationId) return;
    const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss:' : 'ws:'}//${location.host}/api/voice`); socket = ws; ws.binaryType = 'arraybuffer';
    ws.onopen = () => {
      if (id !== conversationId) return;
      const client = sessionStorage.getItem('hearth-voice-client') || crypto.randomUUID();
      sessionStorage.setItem('hearth-voice-client', client);
      ws.send(JSON.stringify({type:'auth', token:adminKey, client}));
    };
    ws.onmessage = e => { if (id !== conversationId) return; if (typeof e.data === 'string') { try { handleEvent(JSON.parse(e.data)); } catch {} } else playAudio(e.data); };
    ws.onerror = () => { if (id === conversationId) setVoiceStatus('Connection error', 'Check your connection and try again.'); };
    ws.onclose = () => { if (id === conversationId) stopConversation('Disconnected'); };
    micSource = audioContext.createMediaStreamSource(stream); processor = audioContext.createScriptProcessor(2048, 1, 1);
    // Preserve the fractional sample position across callbacks to avoid pitch and timing drift.
    let samples = new Float32Array(0), position = 0; const step = audioContext.sampleRate / 16000;
    processor.onaudioprocess = e => {
      if (!voiceReady || ws.readyState !== WebSocket.OPEN || id !== conversationId) return;
      const input = e.inputBuffer.getChannelData(0); const combined = new Float32Array(samples.length + input.length); combined.set(samples); combined.set(input, samples.length);
      const output = [];
      while (position + 1 < combined.length) { const index = Math.floor(position), fraction = position - index; output.push(combined[index] * (1 - fraction) + combined[index + 1] * fraction); position += step; }
      const consumed = Math.min(combined.length, Math.floor(position)); samples = combined.slice(consumed); position -= consumed;
      const pcm = new ArrayBuffer(output.length * 2), view = new DataView(pcm);
      output.forEach((value, i) => { const sample = Math.max(-1, Math.min(1, value)); view.setInt16(i * 2, sample < 0 ? sample * 32768 : sample * 32767, true); });
      if (pcm.byteLength) ws.send(pcm);
    };
    micSource.connect(processor); processor.connect(audioContext.destination); connecting = false; $('#voice-orb').classList.add('active');
  } catch(error) { if (id === conversationId) { stopConversation('Couldn’t start conversation'); $('#voice-hint').textContent = error.message || 'Check microphone permissions and try again.'; } }
}
$('#voice-button').addEventListener('click', () => { if (socket || connecting || audioContext) stopConversation(); else startConversation(); });
window.addEventListener('pagehide', () => stopConversation());

