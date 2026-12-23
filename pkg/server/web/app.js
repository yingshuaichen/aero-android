(() => {
  "use strict";

  const PROTO_VERSION = 1;
  const HEADER_SIZE = 12;
  const Frame = {
    VideoConfig: 0x01, VideoKeyframe: 0x02, VideoPFrame: 0x03, ScreenMeta: 0x04,
    ClipboardEvent: 0x05, Pong: 0x06, VideoJPEG: 0x07, AudioConfig: 0x08, AudioPacket: 0x09,
    TouchEvent: 0x10, ScrollEvent: 0x11, KeyEvent: 0x12, TextInject: 0x13,
    SetClipboard: 0x14, SetQuality: 0x15, Ping: 0x16, DeviceCommand: 0x17,
  };
  const TouchAction = { Down: 0, Up: 1, Move: 2, Cancel: 3 };
  const DeviceCmd = { ScreenPowerOff: 2, VolumeUp: 5, VolumeDown: 6 };

  const $ = (id) => document.getElementById(id);
  const canvas = $("screen");
  const ctx2d = canvas.getContext("2d");
  const canvasWrap = $("canvas-wrap");
  const emptyStage = $("empty-stage");
  const highlightBox = $("highlight-box");

  const state = {
    devices: [],
    activeSerial: new URLSearchParams(location.search).get("serial") || "",
    ws: null, pingTimer: null, statsTimer: null,
    codedW: 0, codedH: 0, physW: 0, physH: 0,
    decoder: null, spsPps: null,
    frameCountWindow: 0, lastFpsTick: performance.now(),
    snapshot: null, webviews: [], activeWebView: null,
    activePointerId: null, lastTouchPoint: null,
    audio: null, recorder: null, recordChunks: [],
    gridWallOpen: false, wallStreams: [],
  };

  function encodeFrame(type, flags, tsUs, payload) {
    const body = payload ? new Uint8Array(payload) : new Uint8Array(0);
    const buf = new ArrayBuffer(HEADER_SIZE + body.byteLength);
    const view = new DataView(buf);
    view.setUint8(0, PROTO_VERSION);
    view.setUint8(1, type);
    view.setUint16(2, flags & 0xffff, false);
    view.setBigUint64(4, BigInt(Math.max(0, Math.floor(tsUs))), false);
    new Uint8Array(buf, HEADER_SIZE).set(body);
    return buf;
  }

  function encodeTouch(action, pointerId, x, y, screenW, screenH) {
    const pl = new ArrayBuffer(14);
    const v = new DataView(pl);
    v.setUint32(0, pointerId >>> 0, false);
    v.setUint16(4, Math.max(0, Math.min(screenW - 1, Math.round(x))), false);
    v.setUint16(6, Math.max(0, Math.min(screenH - 1, Math.round(y))), false);
    v.setUint16(8, screenW, false);
    v.setUint16(10, screenH, false);
    v.setUint16(12, action === TouchAction.Up ? 0 : 65535, false);
    return encodeFrame(Frame.TouchEvent, action, Date.now() * 1000, pl);
  }

  function encodeScroll(x, y, screenW, screenH, hScroll, vScroll) {
    const pl = new ArrayBuffer(16);
    const v = new DataView(pl);
    v.setUint16(0, Math.max(0, Math.min(screenW - 1, Math.round(x))), false);
    v.setUint16(2, Math.max(0, Math.min(screenH - 1, Math.round(y))), false);
    v.setUint16(4, screenW, false);
    v.setUint16(6, screenH, false);
    v.setInt32(8, Math.round(hScroll), false);
    v.setInt32(12, Math.round(vScroll), false);
    return encodeFrame(Frame.ScrollEvent, 0, Date.now() * 1000, pl);
  }

  function encodeSetQuality(preset) {
    const map = {
      fluent: { maxSize: 544, bitRate: 1500000, maxFps: 30 },
      hd: { maxSize: 720, bitRate: 3000000, maxFps: 60 },
      original: { maxSize: 1088, bitRate: 6000000, maxFps: 60 },
    };
    const cfg = map[preset] || map.original;
    const pl = new ArrayBuffer(6);
    const v = new DataView(pl);
    v.setUint16(0, cfg.maxSize, false);
    v.setUint32(2, cfg.bitRate, false);
    return encodeFrame(Frame.SetQuality, cfg.maxFps, Date.now() * 1000, pl);
  }

  function extractAvcCodec(annexB) {
    const fallback = "avc1.42e01f";
    if (!annexB || annexB.length < 7) return fallback;
    const findStart = (offset) => {
      for (let i = offset; i <= annexB.length - 3; i++) {
        if (annexB[i] === 0 && annexB[i + 1] === 0) {
          if (annexB[i + 2] === 1) return { s: i, n: i + 3 };
          if (i + 3 < annexB.length && annexB[i + 2] === 0 && annexB[i + 3] === 1) return { s: i, n: i + 4 };
        }
      }
      return null;
    };
    let cursor = 0;
    while (cursor < annexB.length) {
      const sc = findStart(cursor);
      if (!sc || sc.n >= annexB.length) break;
      const next = findStart(sc.n + 1);
      const end = next ? next.s : annexB.length;
      const hdr = annexB[sc.n];
      if ((hdr & 0x80) === 0 && (hdr & 0x1f) === 7) {
        const rbsp = [];
        let zeros = 0;
        for (let i = sc.n + 1; i < end && rbsp.length < 3; i++) {
          const b = annexB[i];
          if (zeros === 2 && b === 0x03) { zeros = 0; continue; }
          rbsp.push(b);
          zeros = b === 0 ? zeros + 1 : 0;
        }
        if (rbsp.length === 3) {
          const hex = (n) => (n & 0xff).toString(16).padStart(2, "0");
          return `avc1.${hex(rbsp[0])}${hex(rbsp[1])}${hex(rbsp[2])}`;
        }
        return fallback;
      }
      cursor = end;
    }
    return fallback;
  }

  class WebAudioPlayer {
    constructor() { this.ctx = null; this.gain = null; this.cfg = null; this.nextTime = 0; this.muted = false; }
    configure(sampleRate, channels, codec) {
      this.cfg = { sampleRate: sampleRate || 48000, channels: channels || 2, codec };
      this.nextTime = 0;
      $("hud-audio").textContent = this.muted ? "Audio: muted" : `Audio: ${this.cfg.sampleRate / 1000}kHz ${this.cfg.channels}ch`;
    }
    unlock() {
      if (!this.cfg) return;
      const Ctor = window.AudioContext || window.webkitAudioContext;
      if (!Ctor) return;
      if (!this.ctx) {
        try { this.ctx = new Ctor({ sampleRate: this.cfg.sampleRate, latencyHint: "interactive" }); } catch { this.ctx = new Ctor(); }
        this.gain = this.ctx.createGain();
        this.gain.gain.value = this.muted ? 0 : 1;
        this.gain.connect(this.ctx.destination);
      }
      if (this.ctx.state === "suspended") this.ctx.resume().catch(() => {});
    }
    toggleMute() {
      this.muted = !this.muted;
      if (this.gain) this.gain.gain.value = this.muted ? 0 : 1;
      if (!this.muted) this.unlock();
      $("hud-audio").textContent = !this.cfg ? "Audio: off" : (this.muted ? "Audio: muted" : `Audio: ${this.cfg.sampleRate / 1000}kHz ${this.cfg.channels}ch`);
    }
    feed(bytes) {
      if (this.muted || !this.cfg || this.cfg.codec !== 1 || bytes.byteLength < 2) return;
      this.unlock();
      if (!this.ctx || this.ctx.state !== "running") return;
      const { sampleRate, channels } = this.cfg;
      const frameCount = Math.floor(bytes.byteLength / (channels * 2));
      if (frameCount <= 0) return;
      const buf = this.ctx.createBuffer(channels, frameCount, sampleRate);
      const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
      for (let ch = 0; ch < channels; ch++) {
        const out = buf.getChannelData(ch);
        for (let i = 0; i < frameCount; i++) out[i] = view.getInt16((i * channels + ch) * 2, true) / 32768;
      }
      const now = this.ctx.currentTime;
      if (this.nextTime < now || this.nextTime - now > 0.18) this.nextTime = now + 0.02;
      const src = this.ctx.createBufferSource();
      src.buffer = buf;
      src.connect(this.gain);
      src.start(this.nextTime);
      this.nextTime += buf.duration;
    }
    destroy() {
      if (this.ctx) { this.ctx.close().catch(() => {}); this.ctx = null; this.gain = null; }
      this.cfg = null;
      $("hud-audio").textContent = "Audio: off";
    }
  }
  state.audio = new WebAudioPlayer();

  function resetDecoder() {
    if (state.decoder) { try { state.decoder.close(); } catch {} state.decoder = null; }
    state.spsPps = null;
    state.needsKeyframe = true;
  }

  function ensureWebCodecs(spsPps) {
    resetDecoder();
    state.spsPps = new Uint8Array(spsPps);
    if (typeof window.VideoDecoder !== "function" || typeof window.EncodedVideoChunk !== "function") {
      $("hud-decoder").textContent = window.isSecureContext ? "WebCodecs unavailable" : "Use localhost/HTTPS for H.264";
      return;
    }
    const codec = extractAvcCodec(state.spsPps);
    state.needsKeyframe = true;
    state.decoder = new window.VideoDecoder({
      output: (frame) => {
        if (canvas.width !== frame.displayWidth || canvas.height !== frame.displayHeight) {
          canvas.width = frame.displayWidth; canvas.height = frame.displayHeight;
        }
        ctx2d.drawImage(frame, 0, 0, canvas.width, canvas.height);
        frame.close();
        recordRenderedFrame();
      },
      error: () => {
        const cached = state.spsPps;
        resetDecoder();
        if (cached && cached.byteLength > 0) {
          try { ensureWebCodecs(cached); } catch {}
        }
      },
    });
    state.decoder.configure({ codec, optimizeForLatency: true, hardwareAcceleration: "prefer-hardware" });
    $("hud-decoder").textContent = `WebCodecs GPU (${codec})`;
  }

  function feedH264(isKey, tsUs, nalu) {
    if (!state.decoder || state.decoder.state !== "configured") return;
    if (state.needsKeyframe && !isKey) return;
    if (!isKey && state.decoder.decodeQueueSize > 8) {
      state.needsKeyframe = true;
      return;
    }
    let chunkData = nalu;
    if (isKey) {
      state.needsKeyframe = false;
      if (state.spsPps && state.spsPps.byteLength > 0) {
        const merged = new Uint8Array(state.spsPps.byteLength + nalu.byteLength);
        merged.set(state.spsPps, 0); merged.set(nalu, state.spsPps.byteLength); chunkData = merged;
      }
    }
    try {
      state.decoder.decode(new window.EncodedVideoChunk({ type: isKey ? "key" : "delta", timestamp: Number(tsUs), data: chunkData }));
    } catch {
      state.needsKeyframe = true;
    }
  }

  let jpegBusy = false;
  let pendingJPEG = null;
  function feedJPEG(jpegBytes) {
    if (state.decoder) resetDecoder();
    if (jpegBusy) { pendingJPEG = new Uint8Array(jpegBytes); return; }
    jpegBusy = true;
    $("hud-decoder").textContent = "MJPEG Fallback";
    createImageBitmap(new Blob([jpegBytes], { type: "image/jpeg" })).then((bmp) => {
      if (canvas.width !== bmp.width || canvas.height !== bmp.height) { canvas.width = bmp.width; canvas.height = bmp.height; }
      ctx2d.drawImage(bmp, 0, 0); bmp.close(); recordRenderedFrame();
    }).catch(() => {}).finally(() => {
      jpegBusy = false;
      if (pendingJPEG) { const next = pendingJPEG; pendingJPEG = null; feedJPEG(next); }
    });
  }

  function recordRenderedFrame() {
    state.frameCountWindow++;
    const now = performance.now();
    if (now - state.lastFpsTick >= 1000) {
      $("hud-fps").textContent = `${Math.round((state.frameCountWindow * 1000) / (now - state.lastFpsTick))} fps`;
      state.frameCountWindow = 0; state.lastFpsTick = now;
    }
  }

  function handleBinaryFrame(ab) {
    if (ab.byteLength < HEADER_SIZE) return;
    const view = new DataView(ab);
    if (view.getUint8(0) !== PROTO_VERSION) return;
    const type = view.getUint8(1);
    const tsUs = view.getBigUint64(4, false);
    const payload = new Uint8Array(ab, HEADER_SIZE);
    switch (type) {
      case Frame.ScreenMeta:
        if (payload.byteLength >= 8) {
          const pv = new DataView(ab, HEADER_SIZE, 8);
          state.codedW = pv.getUint16(0, false); state.codedH = pv.getUint16(2, false);
          state.physW = pv.getUint16(4, false) || state.codedW; state.physH = pv.getUint16(6, false) || state.codedH;
        }
        break;
      case Frame.VideoConfig: ensureWebCodecs(payload); break;
      case Frame.VideoKeyframe: feedH264(true, tsUs, payload); break;
      case Frame.VideoPFrame: feedH264(false, tsUs, payload); break;
      case Frame.VideoJPEG: feedJPEG(payload); break;
      case Frame.AudioConfig:
        if (payload.byteLength >= 8) {
          const av = new DataView(ab, HEADER_SIZE, 8);
          state.audio.configure(av.getUint32(0, false), av.getUint16(4, false), av.getUint16(6, false));
        }
        break;
      case Frame.AudioPacket: state.audio.feed(payload); break;
      case Frame.ClipboardEvent: {
        const text = new TextDecoder().decode(payload);
        if (text && navigator.clipboard && navigator.clipboard.writeText) navigator.clipboard.writeText(text).catch(() => {});
        $("text-input").placeholder = `Device clipboard: ${text.slice(0, 60)}`;
        break;
      }
      case Frame.Pong:
        $("hud-rtt").textContent = `${Math.max(0, Math.round(Date.now() - Number(tsUs) / 1000))} ms`;
        break;
    }
  }

  function sendWS(buf) { if (state.ws && state.ws.readyState === WebSocket.OPEN) state.ws.send(buf); }

  function stopActiveRecording() {
    if (state.recorder && state.recorder.state === "recording") { try { state.recorder.stop(); } catch {} }
    if (state.recordStream) { try { state.recordStream.getTracks().forEach((t) => t.stop()); } catch {} state.recordStream = null; }
    const btn = $("btn-record");
    if (btn) { btn.classList.remove("recording"); btn.textContent = "Record"; }
  }

  function disconnectStream() {
    stopActiveRecording();
    if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
    if (state.statsTimer) { clearInterval(state.statsTimer); state.statsTimer = null; }
    if (state.ws) { try { state.ws.close(); } catch {} state.ws = null; }
    state.activePointerId = null; state.lastTouchPoint = null; pendingJPEG = null;
    resetDecoder(); state.audio.destroy();
    $("stream-dot").className = "status-dot"; $("hud-decoder").textContent = "Disconnected";
    $("hud-fps").textContent = "0 fps"; $("hud-rtt").textContent = "-- ms";
  }

  function resetInspectorState() {
    state.snapshot = null; state.webviews = []; state.activeWebView = null;
    highlightBox.style.display = "none";
    $("snapshot-meta").textContent = "No snapshot"; $("tree-list").innerHTML = "";
    $("webview-meta").textContent = "Not scanned"; $("webview-list").innerHTML = "";
    $("webview-out").textContent = "Select a target page and run JS...";
  }

  function connectDevice(serial) {
    if (state.gridWallOpen) closeGridWall();
    disconnectStream();
    if (state.activeSerial !== serial) resetInspectorState();
    state.activeSerial = serial;
    renderDeviceList();
    emptyStage.style.display = "none";
    canvasWrap.style.display = "inline-flex";
    highlightBox.style.display = "none";

    const url = new URL(location.href);
    url.searchParams.set("serial", serial);
    history.replaceState(null, "", url.toString());

    const wsProto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${wsProto}//${location.host}/api/v1/devices/${encodeURIComponent(serial)}/stream`);
    ws.binaryType = "arraybuffer";
    state.ws = ws;
    $("stream-dot").className = "status-dot warn"; $("hud-decoder").textContent = "Connecting...";

    ws.onopen = () => {
      $("stream-dot").className = "status-dot live";
      state.pingTimer = setInterval(() => sendWS(encodeFrame(Frame.Ping, 0, Date.now() * 1000)), 2500);
      pollPoolStats();
      state.statsTimer = setInterval(pollPoolStats, 3000);
    };
    ws.onmessage = (ev) => { if (ev.data instanceof ArrayBuffer) handleBinaryFrame(ev.data); };
    ws.onclose = () => {
      if (state.ws === ws) {
        if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
        if (state.statsTimer) { clearInterval(state.statsTimer); state.statsTimer = null; }
        state.activePointerId = null; state.lastTouchPoint = null; state.ws = null;
        $("stream-dot").className = "status-dot"; $("hud-decoder").textContent = "Stream Closed";
      }
    };
  }

  function mapPoint(ev) {
    const rect = canvas.getBoundingClientRect();
    const w = state.codedW || canvas.width || 360;
    const h = state.codedH || canvas.height || 780;
    const rx = Math.max(0, Math.min(1, (ev.clientX - rect.left) / Math.max(1, rect.width)));
    const ry = Math.max(0, Math.min(1, (ev.clientY - rect.top) / Math.max(1, rect.height)));
    return { x: Math.floor(rx * (w - 1)), y: Math.floor(ry * (h - 1)), w, h };
  }

  canvas.addEventListener("pointerdown", (ev) => {
    if (!state.ws || ev.button !== 0) return;
    state.audio.unlock(); ev.preventDefault();
    state.activePointerId = ev.pointerId;
    const pt = mapPoint(ev); state.lastTouchPoint = pt;
    try { canvas.setPointerCapture(ev.pointerId); } catch {}
    sendWS(encodeTouch(TouchAction.Down, ev.pointerId, pt.x, pt.y, pt.w, pt.h));
  });
  window.addEventListener("pointermove", (ev) => {
    if (state.activePointerId !== ev.pointerId) return;
    const pt = mapPoint(ev);
    if (state.lastTouchPoint && state.lastTouchPoint.x === pt.x && state.lastTouchPoint.y === pt.y) return;
    state.lastTouchPoint = pt;
    sendWS(encodeTouch(TouchAction.Move, ev.pointerId, pt.x, pt.y, pt.w, pt.h));
  });
  function finishPointer(ev, cancelled) {
    if (state.activePointerId !== ev.pointerId) return;
    const pt = mapPoint(ev); state.activePointerId = null; state.lastTouchPoint = null;
    sendWS(encodeTouch(cancelled ? TouchAction.Cancel : TouchAction.Up, ev.pointerId, pt.x, pt.y, pt.w, pt.h));
  }
  window.addEventListener("pointerup", (ev) => finishPointer(ev, false));
  window.addEventListener("pointercancel", (ev) => finishPointer(ev, true));
  canvas.addEventListener("wheel", (ev) => {
    if (!state.ws) return; ev.preventDefault();
    const pt = mapPoint(ev);
    // Normalize pixel wheel deltas (~100px per notch) to Scrcpy ticks (~[-3, +3]) instead of saturating max 16x speed.
    const toTicks = (delta) => {
      if (!delta) return 0;
      const raw = ev.deltaMode === 1 ? -delta : -delta / 40;
      return Math.max(-4, Math.min(4, Math.round(raw) || (raw > 0 ? 1 : -1)));
    };
    sendWS(encodeScroll(pt.x, pt.y, pt.w, pt.h, toTicks(ev.deltaX), toTicks(ev.deltaY)));
  }, { passive: false });

  function toggleRecord() {
    const btn = $("btn-record");
    if (state.recorder && state.recorder.state === "recording") { stopActiveRecording(); return; }
    if (!state.activeSerial || !state.ws) return;
    if (typeof canvas.captureStream !== "function" || typeof window.MediaRecorder !== "function") return;
    const candidates = ["video/webm;codecs=vp9", "video/webm;codecs=vp8", "video/webm", "video/mp4"];
    const mimeType = typeof MediaRecorder.isTypeSupported === "function" ? (candidates.find((m) => MediaRecorder.isTypeSupported(m)) || "") : "";
    try {
      state.recordChunks = [];
      const stream = canvas.captureStream(60);
      state.recordStream = stream;
      const rec = mimeType ? new MediaRecorder(stream, { mimeType }) : new MediaRecorder(stream);
      const ext = (mimeType || "").includes("mp4") ? "mp4" : "webm";
      rec.ondataavailable = (ev) => { if (ev.data && ev.data.size > 0) state.recordChunks.push(ev.data); };
      rec.onstop = () => {
        if (state.recordStream) { try { state.recordStream.getTracks().forEach((t) => t.stop()); } catch {} state.recordStream = null; }
        if (state.recordChunks.length === 0) return;
        const blob = new Blob(state.recordChunks, { type: mimeType || "video/webm" });
        const a = document.createElement("a"); a.href = URL.createObjectURL(blob);
        a.download = `aero-android-${state.activeSerial || "recording"}-${Date.now()}.${ext}`; a.click();
        setTimeout(() => URL.revokeObjectURL(a.href), 5000);
      };
      rec.start(250); state.recorder = rec; btn.classList.add("recording"); btn.textContent = "Stop Rec";
    } catch (err) {
      $("hud-decoder").textContent = `Record unsupported: ${err.message || err}`;
    }
  }

  function closeGridWall() {
    for (const item of state.wallStreams) { try { item.ws.close(); } catch {} try { if (item.decoder) item.decoder.close(); } catch {} }
    state.wallStreams = []; state.gridWallOpen = false;
    $("grid-wall").style.display = "none"; $("grid-wall").innerHTML = "";
    $("btn-grid-wall").classList.remove("primary");
    if (state.activeSerial) canvasWrap.style.display = "inline-flex"; else emptyStage.style.display = "block";
  }

  function openGridWall() {
    state.gridWallOpen = true; $("btn-grid-wall").classList.add("primary");
    canvasWrap.style.display = "none"; emptyStage.style.display = "none";
    const wall = $("grid-wall"); wall.innerHTML = ""; wall.style.display = "grid";
    for (const d of state.devices) {
      const tile = document.createElement("div"); tile.className = "wall-tile";
      tile.innerHTML = `<div class="wall-tile-head"><span>${escapeHtml(d.model || d.serial)}</span><span class="pill ok">${escapeHtml(d.osVersion || "Android")}</span></div><canvas width="360" height="720"></canvas>`;
      const tc = tile.querySelector("canvas"); const tctx = tc.getContext("2d");
      tile.onclick = () => { closeGridWall(); connectDevice(d.serial); };
      wall.appendChild(tile);
      const wsProto = location.protocol === "https:" ? "wss:" : "ws:";
      const ws = new WebSocket(`${wsProto}//${location.host}/api/v1/devices/${encodeURIComponent(d.serial)}/stream?readonly=1`);
      ws.binaryType = "arraybuffer";
      const entry = { ws, decoder: null, sps: null, needsKey: true, jpegBusy: false };
      state.wallStreams.push(entry);
      ws.onmessage = (ev) => {
        if (!(ev.data instanceof ArrayBuffer) || ev.data.byteLength < HEADER_SIZE) return;
        const view = new DataView(ev.data); const type = view.getUint8(1); const tsUs = view.getBigUint64(4, false);
        const pl = new Uint8Array(ev.data, HEADER_SIZE);
        if (type === Frame.VideoConfig && typeof window.VideoDecoder === "function") {
          entry.sps = new Uint8Array(pl); entry.needsKey = true;
          try { if (entry.decoder) entry.decoder.close(); } catch {}
          entry.decoder = new window.VideoDecoder({
            output: (f) => { if (tc.width !== f.displayWidth || tc.height !== f.displayHeight) { tc.width = f.displayWidth; tc.height = f.displayHeight; } tctx.drawImage(f, 0, 0, tc.width, tc.height); f.close(); },
            error: () => { entry.needsKey = true; },
          });
          entry.decoder.configure({ codec: extractAvcCodec(entry.sps), optimizeForLatency: true });
        } else if ((type === Frame.VideoKeyframe || type === Frame.VideoPFrame) && entry.decoder && entry.decoder.state === "configured") {
          const isKey = type === Frame.VideoKeyframe;
          if (entry.needsKey && !isKey) return;
          if (isKey) entry.needsKey = false;
          let data = pl;
          if (isKey && entry.sps) { const m = new Uint8Array(entry.sps.byteLength + pl.byteLength); m.set(entry.sps, 0); m.set(pl, entry.sps.byteLength); data = m; }
          try { entry.decoder.decode(new window.EncodedVideoChunk({ type: isKey ? "key" : "delta", timestamp: Number(tsUs), data })); } catch { entry.needsKey = true; }
        } else if (type === Frame.VideoJPEG && !entry.jpegBusy) {
          entry.jpegBusy = true;
          createImageBitmap(new Blob([pl], { type: "image/jpeg" })).then((b) => { if (tc.width !== b.width || tc.height !== b.height) { tc.width = b.width; tc.height = b.height; } tctx.drawImage(b, 0, 0, tc.width, tc.height); b.close(); }).catch(() => {}).finally(() => { entry.jpegBusy = false; });
        }
      };
    }
  }

  async function refreshDevices() {
    try {
      const res = await fetch("/api/v1/devices");
      if (!res.ok) return;
      const data = await res.json();
      state.devices = Array.isArray(data.devices) ? data.devices : [];
      $("device-count").textContent = String(state.devices.length);
      renderDeviceList();
      if (!state.activeSerial && state.devices.length === 1) connectDevice(state.devices[0].serial);
      else if (state.activeSerial && !state.ws && state.devices.some((d) => d.serial === state.activeSerial)) connectDevice(state.activeSerial);
    } catch {}
  }

  function renderDeviceList() {
    const root = $("device-list"); root.innerHTML = "";
    if (state.devices.length === 0) {
      root.innerHTML = `<div class="device-meta" style="padding:12px;">No Android device detected.<br/>Enable USB Debugging and accept the RSA authorization dialog.</div>`;
      return;
    }
    for (const d of state.devices) {
      const card = document.createElement("div");
      card.className = "device-card" + (d.serial === state.activeSerial ? " active" : "");
      card.innerHTML = `
        <div class="device-title"><span>${escapeHtml(d.model || d.serial)}</span><span class="pill ok">${escapeHtml(d.osVersion || "Android")}</span></div>
        <div class="device-meta">${escapeHtml(d.serial)}</div>
        <div class="pill-row">
          <span class="pill">${escapeHtml(d.connectionType || "usb")}</span>
          ${d.width && d.height ? `<span class="pill">${d.width}x${d.height}</span>` : ""}
          ${d.sdkInt ? `<span class="pill ok">API ${d.sdkInt}</span>` : ""}
          ${typeof d.battery === "number" && d.battery >= 0 ? `<span class="pill">${d.battery}%</span>` : ""}
        </div>`;
      card.onclick = () => connectDevice(d.serial);
      root.appendChild(card);
    }
  }

  async function pollPoolStats() {
    if (!state.activeSerial) return;
    try {
      const res = await fetch("/api/v1/streams"); const data = await res.json();
      const found = (data.streams || []).find((s) => s.serial === state.activeSerial);
      if (found) $("hud-viewers").textContent = `${found.viewers} tab${found.viewers === 1 ? "" : "s"}`;
    } catch {}
  }

  async function dumpUI() {
    if (!state.activeSerial) return;
    $("btn-dump-ui").disabled = true; $("snapshot-meta").textContent = "Dumping UI tree...";
    try {
      const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/ui-tree`);
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
      state.snapshot = data;
      $("snapshot-meta").textContent = `${data.snapshotId || "-"} · ${data.dumpSource || "android"} · ${(data.compactElements || []).length} els`;
      renderTree();
    } catch (err) { $("snapshot-meta").textContent = `Dump failed: ${err.message}`; }
    finally { $("btn-dump-ui").disabled = false; }
  }

  function renderTree() {
    const list = $("tree-list"); list.innerHTML = "";
    const els = (state.snapshot && state.snapshot.compactElements) || [];
    const q = ($("tree-filter").value || "").trim().toLowerCase();
    for (const el of els) {
      const hay = `${el.ref} ${el.text || ""} ${el.contentDesc || ""} ${el.resourceId || ""} ${el.className || ""}`.toLowerCase();
      if (q && !hay.includes(q)) continue;
      const row = document.createElement("div"); row.className = "el-row";
      row.innerHTML = `<div class="el-head"><span class="el-ref">${escapeHtml(el.ref)}</span><span class="el-text">${escapeHtml(el.text || el.contentDesc || el.resourceId || el.className || "(unnamed)")}</span><button style="padding:2px 6px;font-size:11px;">Tap</button></div><div class="el-sub">${escapeHtml(el.className || "")} · (${el.centerX}, ${el.centerY})</div>`;
      row.onmouseenter = () => showHighlight(el);
      row.onmouseleave = () => { highlightBox.style.display = "none"; };
      row.querySelector("button").onclick = async (ev) => {
        ev.stopPropagation();
        await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/action`, {
          method: "POST", headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ action: "tap", x: el.centerX, y: el.centerY }),
        });
      };
      list.appendChild(row);
    }
  }

  function showHighlight(el) {
    if (!state.snapshot || !el || !el.bounds) return;
    const sw = state.snapshot.width || state.physW || state.codedW || 1;
    const sh = state.snapshot.height || state.physH || state.codedH || 1;
    const cw = canvas.clientWidth; const ch = canvas.clientHeight;
    if (!cw || !ch) return;
    highlightBox.style.left = `${(el.bounds.left / sw) * cw}px`;
    highlightBox.style.top = `${(el.bounds.top / sh) * ch}px`;
    highlightBox.style.width = `${Math.max(4, ((el.bounds.right - el.bounds.left) / sw) * cw)}px`;
    highlightBox.style.height = `${Math.max(4, ((el.bounds.bottom - el.bounds.top) / sh) * ch)}px`;
    highlightBox.style.display = "block";
  }

  async function scanWebViews() {
    if (!state.activeSerial) return;
    $("btn-scan-webviews").disabled = true;
    try {
      const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/webviews`);
      const data = await res.json();
      state.webviews = Array.isArray(data.webviews) ? data.webviews : [];
      $("webview-meta").textContent = `${state.webviews.length} WebView(s)`;
      renderWebViews();
    } catch (err) { $("webview-out").textContent = `Scan failed: ${err.message}`; }
    finally { $("btn-scan-webviews").disabled = false; }
  }

  function renderWebViews() {
    const list = $("webview-list"); list.innerHTML = "";
    if (!state.activeWebView && state.webviews.length > 0) state.activeWebView = state.webviews[0];
    for (const wv of state.webviews) {
      const row = document.createElement("div"); row.className = "el-row";
      if (state.activeWebView && state.activeWebView.id === wv.id) row.style.borderColor = "var(--accent)";
      row.innerHTML = `<div class="el-head"><span class="el-ref">${escapeHtml(wv.packageName || wv.socketName)}</span></div><div class="el-text" style="margin-top:4px;">${escapeHtml(wv.title || "(untitled)")}</div><div class="el-sub">${escapeHtml(wv.url || wv.id)}</div>`;
      row.onclick = () => { state.activeWebView = wv; renderWebViews(); };
      list.appendChild(row);
    }
  }

  async function evalWebViewJS() {
    if (!state.activeSerial) return;
    const expr = $("webview-expr").value.trim();
    if (!expr) return;
    const body = { expression: expr };
    if (state.activeWebView) { body.socketName = state.activeWebView.socketName; body.targetId = state.activeWebView.id; }
    $("webview-out").textContent = "Evaluating...";
    try {
      const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/webviews/eval`, {
        method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
      });
      const data = await res.json();
      $("webview-out").textContent = data.error ? `Error: ${data.error}` : `${data.result} (${data.type || "value"})`;
    } catch (err) { $("webview-out").textContent = `Error: ${err.message}`; }
  }

  function sendKeyCode(code) {
    if (!state.activeSerial) return;
    fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/action`, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ action: "keyEvent", keyCode: code }),
    });
  }
  function escapeHtml(s) { return String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c])); }

  $("btn-refresh-devices").onclick = refreshDevices;
  $("btn-theme").onclick = () => document.documentElement.setAttribute("data-theme", document.documentElement.getAttribute("data-theme") === "dark" ? "light" : "dark");
  $("btn-open-tab").onclick = () => window.open(state.activeSerial ? `/?serial=${encodeURIComponent(state.activeSerial)}` : "/", "_blank", "noopener");
  $("btn-audio").onclick = () => state.audio.toggleMute();
  $("btn-record").onclick = toggleRecord;
  $("btn-grid-wall").onclick = () => state.gridWallOpen ? closeGridWall() : openGridWall();
  $("quality-select").onchange = (ev) => sendWS(encodeSetQuality(ev.target.value));
  $("btn-back").onclick = () => sendKeyCode(4);
  $("btn-home").onclick = () => sendKeyCode(3);
  $("btn-recents").onclick = () => sendKeyCode(187);
  $("btn-lock").onclick = () => sendKeyCode(26); // KEYCODE_POWER toggles screen on/off cleanly
  $("btn-vol-up").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.VolumeUp, Date.now() * 1000));
  $("btn-vol-down").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.VolumeDown, Date.now() * 1000));
  $("btn-shot").onclick = () => {
    if (!state.activeSerial) return;
    const a = document.createElement("a"); a.href = `/api/v1/devices/${encodeURIComponent(state.activeSerial)}/screenshot`;
    a.download = `aero-android-${state.activeSerial}.png`; a.click();
  };
  $("btn-send-text").onclick = () => {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return;
    const text = $("text-input").value; if (!text) return;
    sendWS(encodeFrame(Frame.TextInject, 0, Date.now() * 1000, new TextEncoder().encode(text))); $("text-input").value = "";
  };
  $("btn-clipboard").onclick = () => {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return;
    const text = $("text-input").value; if (!text) return;
    sendWS(encodeFrame(Frame.SetClipboard, 1, Date.now() * 1000, new TextEncoder().encode(text))); $("text-input").value = "";
  };
  $("text-input").addEventListener("keydown", (ev) => { if (ev.key === "Enter") $("btn-send-text").click(); });
  $("btn-dump-ui").onclick = dumpUI;
  $("tree-filter").addEventListener("input", renderTree);
  $("btn-scan-webviews").onclick = scanWebViews;
  $("btn-eval-js").onclick = evalWebViewJS;
  $("tab-ui").onclick = () => { $("tab-ui").classList.add("active"); $("tab-webview").classList.remove("active"); $("panel-ui").style.display = "flex"; $("panel-webview").style.display = "none"; };
  $("tab-webview").onclick = () => { $("tab-webview").classList.add("active"); $("tab-ui").classList.remove("active"); $("panel-webview").style.display = "flex"; $("panel-ui").style.display = "none"; scanWebViews(); };

  refreshDevices();
})();
