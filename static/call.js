// ── GoChat calls (1:1, in DMs): voice, video and screen sharing ─────────────
//
// Media flows browser-to-browser over WebRTC. The server only relays the
// signalling messages below over the existing WebSocket ({type:"call"}):
//
//   caller                          callee
//   invite {kind} ────────────────▶ (rings)
//          ◀─────────────────────── accept | reject | busy
//   offer  ───────────────────────▶
//          ◀─────────────────────── answer
//   ice    ◀──────────────────────▶ ice
//   state  ◀──────────────────────▶ state {video, screen}   (camera / screen changes)
//   end    ◀──────────────────────▶ end
//
// Every call reserves one audio and one video channel up front. Turning the
// camera on/off or sharing the screen just swaps the track on the video
// channel (RTCRtpSender.replaceTrack), so no renegotiation is needed, even
// when a voice call turns into a video call.
//
// The server also sends "unavailable" when the callee is offline. Messages are
// echoed to the sender's other tabs/devices; `connId` tells them apart, so a
// second device stops ringing once the call is answered on the first.
//
// Uses globals from index.html: ws, username, notice, api, initials, $.

(() => {
  const RING_TIMEOUT_MS = 45000;
  const DISCONNECT_GRACE_MS = 12000;

  let myConnId = '';
  let iceConfig = null; // /api/rtc/config for the current call (TURN credentials expire, so refetched per call)

  const call = {
    state: 'idle',       // idle | outgoing | incoming | connecting | active
    id: null,
    peer: null,          // other user's username
    role: null,          // caller | callee
    kind: 'video',       // video | voice (how the call started)
    pc: null,
    mic: null,           // MediaStreamTrack (audio)
    cam: null,           // MediaStreamTrack (camera) or null
    screen: null,        // MediaStreamTrack (screen share) or null
    videoSender: null,   // RTCRtpSender of the video channel
    remote: new MediaStream(),
    remoteState: { video: false, screen: false },
    pendingIce: [],
    ringTimer: null,
    discTimer: null,
    clock: null,
    startedAt: 0,
    facing: 'user',
    invited: false,      // the invite actually went out (for the call log)
  };

  const canShareScreen = !!(navigator.mediaDevices && navigator.mediaDevices.getDisplayMedia);

  // ── DOM ──────────────────────────────────────────────────────────────────
  const ui = document.createElement('div');
  ui.id = 'call-overlay';
  ui.innerHTML = `
    <video id="call-remote" autoplay playsinline></video>
    <div id="call-avatar"></div>
    <video id="call-local" autoplay playsinline muted></video>
    <div id="call-top">
      <div id="call-peer"></div>
      <div id="call-status"></div>
      <div id="call-note"></div>
    </div>
    <div id="call-incoming">
      <button class="call-btn decline" id="call-decline" title="Decline"><span class="rot">📞</span></button>
      <button class="call-btn accept" id="call-accept" title="Accept">📹</button>
    </div>
    <div id="call-controls">
      <button class="call-btn" id="call-mute" title="Mute microphone">🎤</button>
      <button class="call-btn" id="call-cam" title="Turn camera on">📷</button>
      <button class="call-btn" id="call-screen" title="Share screen">🖥️</button>
      <button class="call-btn" id="call-flip" title="Switch camera">🔄</button>
      <button class="call-btn hangup" id="call-hangup" title="Hang up"><span class="rot">📞</span></button>
    </div>`;
  document.body.appendChild(ui);
  const remoteVideo = ui.querySelector('#call-remote');
  const localVideo = ui.querySelector('#call-local');
  const statusEl = ui.querySelector('#call-status');
  const noteEl = ui.querySelector('#call-note');
  if (!canShareScreen) $('call-screen').remove();

  function showUI(mode) { // mode: incoming | call | null
    ui.classList.toggle('visible', !!mode);
    ui.classList.toggle('incoming', mode === 'incoming');
    if (mode) {
      ui.querySelector('#call-peer').textContent = call.peer || '';
      ui.querySelector('#call-avatar').textContent = initials(call.peer || '?');
      $('call-accept').textContent = call.kind === 'voice' ? '📞' : '📹';
    }
  }
  function setStatus(t) { statusEl.textContent = t; }

  // ── Ringing sounds ───────────────────────────────────────────────────────
  let audioCtx = null, ringLoop = null;
  function tone(freqs, ms) {
    try {
      audioCtx = audioCtx || new (window.AudioContext || window.webkitAudioContext)();
      const g = audioCtx.createGain();
      g.gain.value = 0.08;
      g.connect(audioCtx.destination);
      freqs.forEach(f => {
        const o = audioCtx.createOscillator();
        o.frequency.value = f;
        o.connect(g);
        o.start();
        o.stop(audioCtx.currentTime + ms / 1000);
      });
    } catch {}
  }
  function startRing(kind) {
    stopRing();
    const play = kind === 'incoming'
      ? () => { tone([880, 660], 400); setTimeout(() => tone([880, 660], 400), 500); navigator.vibrate?.([400, 100, 400]); }
      : () => tone([440, 480], 1000);
    play();
    ringLoop = setInterval(play, kind === 'incoming' ? 2000 : 3000);
  }
  function stopRing() { clearInterval(ringLoop); ringLoop = null; navigator.vibrate?.(0); }

  // ── Signalling ───────────────────────────────────────────────────────────
  function send(action, extra = {}) {
    if (!ws || ws.readyState !== WebSocket.OPEN) return false;
    ws.send(JSON.stringify({ type: 'call', call: action, callId: call.id, to: call.peer, ...extra }));
    return true;
  }
  function sendTo(peer, callId, action) {
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify({ type: 'call', call: action, callId, to: peer }));
    }
  }
  function sendState() {
    if (call.state === 'idle') return;
    send('state', { data: { video: !!(call.screen || call.cam), screen: !!call.screen } });
  }

  // ── Media ────────────────────────────────────────────────────────────────
  function mediaSupported() {
    return !!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia && window.RTCPeerConnection);
  }
  const insecureMsg = 'Calls need a secure connection: open GoChat over https:// (or http://localhost).';

  function getIceConfig() {
    if (!iceConfig) {
      iceConfig = api('/api/rtc/config').catch(() => ({ iceServers: [] }));
    }
    return iceConfig; // a promise, shared by everyone waiting on it
  }

  async function openMic() {
    const s = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } });
    return s.getAudioTracks()[0];
  }
  async function openCam(facing) {
    const s = await navigator.mediaDevices.getUserMedia({
      video: { facingMode: facing, width: { ideal: 1280 }, height: { ideal: 720 } },
    });
    return s.getVideoTracks()[0];
  }

  // startMedia opens the microphone, plus the camera for video calls. A
  // missing/blocked camera turns the call into a voice call instead of failing.
  async function startMedia(wantVideo) {
    call.mic = await openMic();
    if (wantVideo) {
      try { call.cam = await openCam(call.facing); }
      catch { notice('Camera unavailable, continuing with voice only.'); }
    }
    renderLocal();
  }

  function mediaError(e) {
    if (e && e.name === 'NotAllowedError') return 'Microphone permission was denied.';
    if (e && e.name === 'NotFoundError') return 'No microphone found.';
    return 'Could not start the microphone' + (e && e.message ? ': ' + e.message : '.');
  }

  // The track currently sent on the video channel.
  function outgoingVideo() { return call.screen || call.cam || null; }

  async function pushVideo() {
    if (call.videoSender) {
      try { await call.videoSender.replaceTrack(outgoingVideo()); } catch (e) { console.error('replaceTrack', e); }
    }
    renderLocal();
    sendState();
  }

  function renderLocal() {
    const v = outgoingVideo();
    localVideo.srcObject = v ? new MediaStream([v]) : null;
    ui.classList.toggle('local-video', !!v);
    ui.classList.toggle('mirror', !call.screen && !!call.cam && call.facing === 'user');
    ui.classList.toggle('sharing', !!call.screen);
    ui.classList.toggle('cam-on', !!call.cam);
    ui.classList.toggle('muted', !!call.mic && !call.mic.enabled);
    $('call-mute').title = call.mic && !call.mic.enabled ? 'Unmute microphone' : 'Mute microphone';
    $('call-cam').title = call.cam ? 'Turn camera off' : 'Turn camera on';
    if ($('call-screen')) {
      $('call-screen').title = call.screen ? 'Stop sharing screen' : 'Share screen';
      $('call-screen').disabled = !call.pc;
    }
    $('call-flip').style.display = call.cam && !call.screen ? '' : 'none';
  }

  function renderRemote() {
    const hasTrack = call.remote.getVideoTracks().length > 0;
    ui.classList.toggle('has-remote-video', hasTrack && call.remoteState.video);
    ui.classList.toggle('remote-screen', call.remoteState.screen);
    noteEl.textContent = call.remoteState.screen ? `${call.peer} is sharing their screen` : '';
  }

  // ── Peer connection ──────────────────────────────────────────────────────
  async function createPeer() {
    const pc = new RTCPeerConnection(await getIceConfig());
    call.remote = new MediaStream();
    remoteVideo.srcObject = call.remote;

    pc.addTrack(call.mic, new MediaStream([call.mic]));
    if (call.role === 'caller') {
      // Reserve the video channel even for voice calls (see header comment).
      const t = pc.addTransceiver(outgoingVideo() || 'video', { direction: 'sendrecv' });
      call.videoSender = t.sender;
    }

    pc.onicecandidate = e => { if (e.candidate) send('ice', { data: e.candidate.toJSON() }); };
    pc.ontrack = e => {
      call.remote.addTrack(e.track);
      remoteVideo.srcObject = call.remote;
      renderRemote();
    };
    pc.onconnectionstatechange = () => {
      const s = pc.connectionState;
      if (s === 'connected') {
        clearTimeout(call.discTimer);
        if (call.state !== 'active') {
          call.state = 'active';
          call.startedAt = Date.now();
          tickClock();
          call.clock = setInterval(tickClock, 1000);
          renderLocal();
        }
      } else if (s === 'disconnected') {
        setStatus('Reconnecting…');
        clearTimeout(call.discTimer);
        call.discTimer = setTimeout(() => {
          if (pc.connectionState !== 'connected') hangUp('Call dropped.');
        }, DISCONNECT_GRACE_MS);
      } else if (s === 'failed') {
        hangUp('Call failed: could not connect. A TURN server may be needed on this network.');
      }
    };
    call.pc = pc;
    return pc;
  }

  async function flushIce() {
    for (const c of call.pendingIce.splice(0)) {
      try { await call.pc.addIceCandidate(c); } catch {}
    }
  }

  function tickClock() { setStatus(fmt(Math.floor((Date.now() - call.startedAt) / 1000))); }
  function fmt(s) {
    const m = Math.floor(s / 60), r = s % 60;
    return (m >= 60 ? Math.floor(m / 60) + ':' + String(m % 60).padStart(2, '0') : m) + ':' + String(r).padStart(2, '0');
  }

  // ── Actions ──────────────────────────────────────────────────────────────
  async function startCall(peer, kind = 'video') {
    if (call.state !== 'idle') { notice('You are already in a call.'); return; }
    if (!mediaSupported()) { notice(insecureMsg); return; }
    if (!ws || ws.readyState !== WebSocket.OPEN) { notice('Not connected. Try again in a moment.'); return; }

    Object.assign(call, {
      state: 'outgoing', id: crypto.randomUUID ? crypto.randomUUID() : String(Math.random()).slice(2),
      peer, role: 'caller', kind, invited: false, pendingIce: [], remoteState: { video: false, screen: false },
    });
    showUI('call');
    setStatus(kind === 'video' ? 'Starting camera…' : 'Starting microphone…');
    try {
      await startMedia(kind === 'video');
    } catch (e) {
      cleanup();
      notice(mediaError(e));
      return;
    }
    if (call.state !== 'outgoing') { stopLocal(); return; } // cancelled meanwhile
    getIceConfig(); // warm the cache while it rings
    call.invited = send('invite', { data: { kind } });
    setStatus('Calling…');
    startRing('outgoing');
    call.ringTimer = setTimeout(() => hangUp('No answer.'), RING_TIMEOUT_MS);
  }

  async function acceptCall() {
    if (call.state !== 'incoming') return;
    stopRing();
    clearTimeout(call.ringTimer);
    if (!mediaSupported()) {
      send('reject');
      cleanup();
      notice(insecureMsg);
      return;
    }
    call.state = 'connecting';
    showUI('call');
    setStatus('Starting microphone…');
    try {
      await startMedia(call.kind === 'video');
    } catch (e) {
      send('reject');
      cleanup();
      notice(mediaError(e));
      return;
    }
    if (call.state !== 'connecting') { stopLocal(); return; }
    await createPeer();
    setStatus('Connecting…');
    send('accept');
  }

  function declineCall() {
    if (call.state !== 'incoming') return;
    send('reject');
    cleanup();
  }

  // hangUp ends the call locally and tells the other side.
  function hangUp(reason) {
    if (call.state === 'idle') return;
    send('end');
    finish(reason);
  }

  // finish writes the call log (caller only, so it appears once) and resets.
  function finish(reason) {
    if (call.role === 'caller' && call.peer && call.invited) {
      const icon = call.kind === 'voice' ? '📞' : '📹';
      const label = call.kind === 'voice' ? 'Voice call' : 'Video call';
      const text = call.startedAt
        ? `${icon} ${label} · ${fmt(Math.floor((Date.now() - call.startedAt) / 1000))}`
        : `${icon} Missed ${label.toLowerCase()}`;
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify({ type: 'text', content: text, to: call.peer }));
      }
    }
    cleanup();
    if (reason) notice(reason);
  }

  function stopLocal() {
    [call.mic, call.cam, call.screen].forEach(t => t && t.stop());
    call.mic = call.cam = call.screen = null;
  }

  function cleanup() {
    stopRing();
    clearTimeout(call.ringTimer);
    clearTimeout(call.discTimer);
    clearInterval(call.clock);
    if (call.pc) { try { call.pc.close(); } catch {} }
    iceConfig = null;
    stopLocal();
    remoteVideo.srcObject = null;
    localVideo.srcObject = null;
    ui.classList.remove('has-remote-video', 'remote-screen', 'local-video', 'muted', 'cam-on', 'sharing', 'swapped', 'mirror');
    noteEl.textContent = '';
    Object.assign(call, {
      state: 'idle', id: null, peer: null, role: null, pc: null, videoSender: null,
      pendingIce: [], startedAt: 0, invited: false, remote: new MediaStream(),
      remoteState: { video: false, screen: false },
    });
    showUI(null);
  }

  // ── Controls ─────────────────────────────────────────────────────────────
  function toggleMute() {
    if (!call.mic) return;
    call.mic.enabled = !call.mic.enabled;
    renderLocal();
  }

  async function toggleCam() {
    if (call.state === 'idle') return;
    if (call.cam) {
      call.cam.stop();
      call.cam = null;
    } else {
      try { call.cam = await openCam(call.facing); }
      catch (e) { notice(e && e.name === 'NotAllowedError' ? 'Camera permission was denied.' : 'No camera available.'); return; }
      if (call.state === 'idle') { call.cam.stop(); call.cam = null; return; }
    }
    await pushVideo();
  }

  async function toggleScreen() {
    if (!canShareScreen || !call.pc) return;
    if (call.screen) { stopScreen(); return; }
    let track;
    try {
      const s = await navigator.mediaDevices.getDisplayMedia({ video: { frameRate: { ideal: 15, max: 30 } }, audio: false });
      track = s.getVideoTracks()[0];
    } catch (e) {
      if (e && e.name !== 'NotAllowedError') notice('Could not share the screen: ' + (e.message || e.name));
      return; // NotAllowedError = user cancelled the picker
    }
    if (call.state === 'idle') { track.stop(); return; }
    track.contentHint = 'detail';                     // favour sharp text over smooth motion
    track.onended = () => { if (call.screen === track) stopScreen(); }; // browser's "Stop sharing"
    call.screen = track;
    await pushVideo();
  }

  function stopScreen() {
    if (!call.screen) return;
    call.screen.onended = null;
    call.screen.stop();
    call.screen = null;
    pushVideo();
  }

  async function flipCamera() {
    if (!call.cam) return;
    const next = call.facing === 'user' ? 'environment' : 'user';
    let t;
    try {
      t = (await navigator.mediaDevices.getUserMedia({ video: { facingMode: { exact: next } } })).getVideoTracks()[0];
    } catch {
      notice('This device has only one camera.');
      return;
    }
    call.cam.stop();
    call.cam = t;
    call.facing = next;
    await pushVideo();
  }

  // ── Incoming signalling ──────────────────────────────────────────────────
  async function onSignal(m) {
    if (m.connId && m.connId === myConnId) return; // our own echo
    const fromMe = (m.username || '').toLowerCase() === username.toLowerCase();

    if (fromMe) {
      // Another tab/device of mine answered or declined: stop ringing here.
      if (call.state === 'incoming' && m.callId === call.id && (m.call === 'accept' || m.call === 'reject')) {
        cleanup();
      }
      return;
    }

    if (m.call === 'invite') {
      if (call.state !== 'idle') { sendTo(m.username, m.callId, 'busy'); return; }
      const kind = m.data && m.data.kind === 'voice' ? 'voice' : 'video';
      Object.assign(call, {
        state: 'incoming', id: m.callId, peer: m.username, role: 'callee', kind,
        pendingIce: [], remoteState: { video: false, screen: false },
      });
      showUI('incoming');
      setStatus(kind === 'voice' ? 'Incoming voice call…' : 'Incoming video call…');
      startRing('incoming');
      call.ringTimer = setTimeout(() => {
        if (call.state === 'incoming') { cleanup(); notice(`Missed call from ${m.username}.`); }
      }, RING_TIMEOUT_MS + 2000);
      return;
    }

    if (m.callId !== call.id || call.state === 'idle') return;

    switch (m.call) {
      case 'unavailable':
        cleanup();
        notice(`${m.username} is offline right now.`);
        return;

      case 'busy':
        finish(`${call.peer} is on another call.`);
        return;

      case 'reject':
        finish(`${call.peer} declined the call.`);
        return;

      case 'end':
        if (call.state === 'incoming') { cleanup(); notice(`Missed call from ${m.username}.`); return; }
        finish('Call ended.');
        return;

      case 'accept': {
        if (call.role !== 'caller' || call.state !== 'outgoing') return;
        stopRing();
        clearTimeout(call.ringTimer);
        call.state = 'connecting';
        setStatus('Connecting…');
        const pc = await createPeer();
        const offer = await pc.createOffer();
        await pc.setLocalDescription(offer);
        send('offer', { data: { type: offer.type, sdp: offer.sdp } });
        sendState();
        return;
      }

      case 'offer': {
        if (call.role !== 'callee' || !call.pc) return;
        await call.pc.setRemoteDescription(m.data);
        // Take over the caller's video channel so we can send camera/screen on it.
        const vt = call.pc.getTransceivers().find(t => t.receiver.track && t.receiver.track.kind === 'video');
        if (vt) {
          vt.direction = 'sendrecv';
          call.videoSender = vt.sender;
          await vt.sender.replaceTrack(outgoingVideo());
        }
        await flushIce();
        const answer = await call.pc.createAnswer();
        await call.pc.setLocalDescription(answer);
        send('answer', { data: { type: answer.type, sdp: answer.sdp } });
        sendState();
        renderLocal();
        return;
      }

      case 'answer':
        if (call.role !== 'caller' || !call.pc) return;
        await call.pc.setRemoteDescription(m.data);
        await flushIce();
        return;

      case 'ice':
        if (!m.data) return;
        if (call.pc && call.pc.remoteDescription) {
          try { await call.pc.addIceCandidate(m.data); } catch {}
        } else {
          call.pendingIce.push(m.data);
        }
        return;

      case 'state':
        call.remoteState = { video: !!(m.data && m.data.video), screen: !!(m.data && m.data.screen) };
        renderRemote();
        return;
    }
  }

  // ── Wiring ───────────────────────────────────────────────────────────────
  $('call-accept').onclick = acceptCall;
  $('call-decline').onclick = declineCall;
  $('call-hangup').onclick = () => hangUp(call.state === 'outgoing' ? 'Call cancelled.' : '');
  $('call-mute').onclick = toggleMute;
  $('call-cam').onclick = toggleCam;
  if ($('call-screen')) $('call-screen').onclick = toggleScreen;
  $('call-flip').onclick = flipCamera;
  // Tap the small preview to swap it with the big one.
  localVideo.onclick = () => ui.classList.toggle('swapped');

  window.addEventListener('beforeunload', () => { if (call.state !== 'idle') send('end'); });

  // Public hooks used by index.html.
  window.gochatCall = {
    setConnId(id) { myConnId = id || ''; },
    onSignal: m => { onSignal(m).catch(e => { console.error('call', e); hangUp('Call error: ' + e.message); }); },
    start: (peer, kind) => startCall(peer, kind),
    hangUp: () => hangUp(''),
    get busy() { return call.state !== 'idle'; },
  };
})();
